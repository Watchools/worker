package transcode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/watchools/worker/internal/capability"
	"github.com/watchools/worker/internal/grant"
	"github.com/watchools/worker/internal/scan"
)

// IdleAfter is how long a session's ffmpeg runs without a request before it
// is killed and the session's files removed.
const IdleAfter = 60 * time.Second

const (
	// cacheDir is the directory below the cache root the manager owns.
	cacheDir = "hls"
	// keepBehind is how many segments behind the playhead stay on disk: two
	// minutes, enough for a short rewind without a new run.
	keepBehind = 120 / SegmentSeconds
	// aheadLimit is how many segments past the encoder a request may be
	// before the run restarts at it (24 s, what ffmpeg reaches before a
	// fresh run would).
	aheadLimit = 4
	// maxSessionBytes caps one session's files; a run past it is stopped
	// and restarted when the player gets there.
	maxSessionBytes = 2 << 30

	hardwareSlots = 3
	softwareSlots = 1

	sweepEvery = time.Second
	idBytes    = 16
)

// pollEvery is how often a request waiting for a file looks again.
var pollEvery = 50 * time.Millisecond

var (
	// ErrBusy means every video transcode slot of this worker is taken.
	ErrBusy = errors.New("transcode: busy")
	// ErrNoSegment means the session has no such file: a segment past the
	// end, an unlisted subtitle, or one the encode ended before.
	ErrNoSegment = errors.New("transcode: no such segment")
	// ErrEnded means the session was closed.
	ErrEnded = errors.New("transcode: session ended")
	// ErrFailed means ffmpeg could not start or exited with an error before
	// writing what was asked for.
	ErrFailed = errors.New("transcode: ffmpeg failed")
)

// Process is one running ffmpeg.
type Process interface {
	// Done is closed once the process exited.
	Done() <-chan struct{}
	// Err is the exit error, nil for a clean exit; read it after Done.
	Err() error
	// Kill ends the process and everything it started, and returns once it
	// exited.
	Kill()
}

// execProcess is a started exec.Cmd as a Process.
type execProcess struct {
	done chan struct{}
	err  error
	kill func()

	// mu orders kill against the exit, so a kill never reaches a pid or job
	// handle the system has already reused.
	mu     sync.Mutex
	exited bool
}

// supervise waits for command and runs release (may be nil) once it exited;
// kill ends the process tree.
func supervise(command *exec.Cmd, kill func(), release func()) *execProcess {
	process := &execProcess{
		done: make(chan struct{}),
		kill: kill,
	}

	go func() {
		err := command.Wait()

		process.mu.Lock()
		process.exited = true

		if release != nil {
			release()
		}

		process.mu.Unlock()

		process.err = err
		close(process.done)
	}()

	return process
}

func (p *execProcess) Done() <-chan struct{} {
	return p.done
}

func (p *execProcess) Err() error {
	return p.err
}

func (p *execProcess) Kill() {
	p.mu.Lock()

	if !p.exited {
		p.kill()
	}

	p.mu.Unlock()

	<-p.done
}

// Starter starts ffmpeg with args. input is the item file opened by the
// caller; off Windows it becomes the child's fd 3 (UnixInput). The caller
// closes input after Starter returns.
type Starter func(args []string, input *os.File) (Process, error)

// Config wires a Manager.
type Config struct {
	// Encoders are the encoders that passed this machine's test encode; they
	// decide which video transcodes run and how many at once.
	Encoders []capability.Encoder
	// CacheRoot is the directory the manager writes below, in its own hls
	// subdirectory, which it empties on first use.
	CacheRoot string
	// Start runs ffmpeg; nil runs the ffmpeg on PATH.
	Start Starter
	// Now is the clock of idle and expiry; nil is time.Now.
	Now func() time.Time
}

// Manager runs the HLS sessions of one LAN server: it owns the cache
// directory, the video transcode slots and the sweep that stops idle, expired
// and oversized runs. It is safe for concurrent use.
type Manager struct {
	encoders []capability.Encoder
	dir      string
	start    Starter
	now      func() time.Time
	// slots is the number of video transcodes that may run at once: 3 with a
	// hardware encoder, 1 with libx264 alone, 0 without an encoder.
	slots    int
	maxBytes int64

	mu       sync.Mutex
	root     *os.Root
	sessions map[string]*Session
	used     int
	closed   bool
	sweeping bool
}

// NewManager builds the Manager for config. It touches no file until the
// first Open.
func NewManager(config Config) *Manager {
	m := &Manager{
		encoders: config.Encoders,
		dir:      filepath.Join(config.CacheRoot, cacheDir),
		start:    config.Start,
		now:      config.Now,
		slots:    slotsFor(config.Encoders),
		maxBytes: maxSessionBytes,
		sessions: map[string]*Session{},
	}

	if m.start == nil {
		m.start = startFFmpeg
	}

	if m.now == nil {
		m.now = time.Now
	}

	return m
}

func slotsFor(encoders []capability.Encoder) int {
	switch {
	case slices.ContainsFunc(encoders, func(encoder capability.Encoder) bool { return encoder.HW }):
		return hardwareSlots
	case len(encoders) > 0:
		return softwareSlots
	default:
		return 0
	}
}

// Params opens one session.
type Params struct {
	// Play is the stream grant's decision; its mode is remux or transcode.
	Play grant.Play
	// Facts are the item's scanned facts; nil is ErrUnknownFacts.
	Facts *scan.Facts
	// Open opens the item for one ffmpeg run: the file confined to its root
	// and its absolute path, which only Windows passes to ffmpeg.
	Open func() (*os.File, string, error)
	// Expires ends the session on the manager's clock.
	Expires time.Time
}

// Open checks that params can play and opens a session for it. Nothing runs
// until the first request. It fails with ErrUnknownFacts, ErrInvalidSpec or
// ErrNoEncoder for a play this item or machine cannot produce, ErrBusy when a
// video transcode finds no free slot, and ErrEnded after Close.
func (m *Manager) Open(params Params) (*Session, error) {
	// 1. Refuse what cannot run before taking anything.
	if params.Facts == nil {
		return nil, fmt.Errorf("%w: no facts", ErrUnknownFacts)
	}

	facts := *params.Facts

	spec, err := specOf(params.Play, facts)
	if err != nil {
		return nil, err
	}

	var encoder capability.Encoder
	if spec.Mode == ModeTranscode {
		if encoder, err = ChooseEncoder(spec.Video.Codec, m.encoders); err != nil {
			return nil, err
		}
	}

	if _, err := Args(spec, facts, encoder, UnixInput, 0, m.dir); err != nil {
		return nil, err
	}

	media, err := MediaPlaylist(spec.Segment, facts.Duration)
	if err != nil {
		return nil, err
	}

	session := &Session{
		m:           m,
		id:          randomID(),
		spec:        spec,
		facts:       facts,
		encoder:     encoder,
		open:        params.Open,
		expires:     params.Expires,
		count:       SegmentCount(facts.Duration),
		extension:   segmentExtension(spec.Segment),
		master:      MasterPlaylist(spec, facts),
		media:       media,
		subtitles:   textSubtitles(facts, params.Play.Subs),
		lastRequest: m.now(),
		extracts:    map[int]*run{},
	}

	// 2. Register it, holding a slot from the start for a video transcode.
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil, ErrEnded
	}

	if err := m.prepare(); err != nil {
		return nil, err
	}

	if spec.Mode == ModeTranscode {
		if m.used >= m.slots {
			return nil, ErrBusy
		}

		m.used++
		session.slot = true
	}

	m.sessions[session.id] = session

	// 3. The sweep runs while any session is open.
	if !m.sweeping {
		m.sweeping = true

		go m.reap()
	}

	return session, nil
}

// Close ends every session, killing its ffmpeg, and refuses new ones. It is
// what the worker calls on exit.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	open := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()

	for _, session := range open {
		session.Close()
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Every session is closed, so none reads the root again.
	if m.root != nil {
		_ = m.root.Close()
	}
}

// prepare empties the cache directory on first use, since no session
// survives a restart, and opens it as the root every session file is reached
// through. m.mu is held.
func (m *Manager) prepare() error {
	if m.root != nil {
		return nil
	}

	if err := os.RemoveAll(m.dir); err != nil {
		return fmt.Errorf("clear cache %s: %w", m.dir, err)
	}

	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return fmt.Errorf("create cache %s: %w", m.dir, err)
	}

	root, err := os.OpenRoot(m.dir)
	if err != nil {
		return fmt.Errorf("open cache %s: %w", m.dir, err)
	}

	m.root = root

	return nil
}

func (m *Manager) acquire() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed || m.used >= m.slots {
		return false
	}

	m.used++

	return true
}

func (m *Manager) release() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.used--
}

func (m *Manager) forget(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.sessions, id)
}

// reap sweeps every second until no session is left.
func (m *Manager) reap() {
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()

	for range ticker.C {
		if !m.sweep() {
			return
		}
	}
}

// sweep closes expired sessions, stops idle ones and trims the rest; it
// reports whether any session is left.
func (m *Manager) sweep() bool {
	m.mu.Lock()
	open := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()

	now := m.now()
	for _, session := range open {
		session.sweep(now)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.sessions) == 0 || m.closed {
		m.sweeping = false

		return false
	}

	return true
}

// Session is one HLS rendition of one item, written by at most one ffmpeg
// run at a time into its own directory below the cache root, named by an
// internal id and never by the bearer token. A segment is handed out only
// once it is complete: its successor exists, or the run that wrote it exited
// cleanly. It is safe for concurrent use.
type Session struct {
	m         *Manager
	id        string
	spec      Spec
	facts     scan.Facts
	encoder   capability.Encoder
	open      func() (*os.File, string, error)
	expires   time.Time
	count     int
	extension string
	master    string
	media     string
	subtitles []scan.SubtitleStream

	mu     sync.Mutex
	closed bool
	// slot is set while the session holds a video transcode slot.
	slot bool
	// hasDir is set while the session directory may exist.
	hasDir bool
	// run is the last HLS run; extracts the subtitle runs by stream index.
	run         *run
	extracts    map[int]*run
	playhead    int
	lastRequest time.Time
	inflight    int
}

// run is one ffmpeg process and what became of it.
type run struct {
	proc  Process
	start int
	// settled is set once the exit was accounted for; killed and failed say
	// how it ended. A run neither killed nor failed wrote to the end.
	settled bool
	killed  bool
	failed  bool
}

func (r *run) live() bool {
	return r != nil && !r.settled
}

// Master is the master playlist.
func (s *Session) Master() string {
	return s.master
}

// Media is the variant playlist.
func (s *Session) Media() string {
	return s.media
}

// Extension is the segment file extension, ".ts" or ".m4s".
func (s *Session) Extension() string {
	return s.extension
}

// Subtitles are the granted embedded text subtitles, in grant order;
// Subtitle(i) serves the i-th as WebVTT. A granted image subtitle is left
// out, since it cannot become text.
func (s *Session) Subtitles() []scan.SubtitleStream {
	return s.subtitles
}

// Segment returns segment n, opened for reading, once it is complete. It
// starts or restarts the run when n is not on disk and the encoder is not
// about to write it, and waits otherwise until ctx ends. It fails with
// ErrNoSegment past the end, ErrBusy when a restart finds no transcode slot,
// ErrFailed when ffmpeg failed, ErrEnded once the session closed.
func (s *Session) Segment(ctx context.Context, n int) (*os.File, error) {
	if n < 0 || n >= s.count {
		return nil, ErrNoSegment
	}

	s.begin(n)
	defer s.end()

	started := false

	return s.await(ctx, func() (*os.File, bool, error) {
		return s.segmentStep(n, &started)
	})
}

// Init returns the fMP4 init segment once the run's first segment is
// complete, starting a run at the playhead when none is writing it. It fails
// with ErrNoSegment for a TS session.
func (s *Session) Init(ctx context.Context) (*os.File, error) {
	if s.spec.Segment != SegmentFMP4 {
		return nil, ErrNoSegment
	}

	s.begin(-1)
	defer s.end()

	started := false

	return s.await(ctx, func() (*os.File, bool, error) {
		return s.initStep(&started)
	})
}

// Subtitle returns the i-th of Subtitles as WebVTT, extracted by one ffmpeg
// run on the first request and kept for the next ones.
func (s *Session) Subtitle(ctx context.Context, i int) (*os.File, error) {
	if i < 0 || i >= len(s.subtitles) {
		return nil, ErrNoSegment
	}

	index := s.subtitles[i].Index

	s.begin(-1)
	defer s.end()

	started := false

	return s.await(ctx, func() (*os.File, bool, error) {
		return s.subtitleStep(index, &started)
	})
}

// Close kills every run of the session, gives back its slot and removes its
// files. Later requests fail with ErrEnded. It is idempotent.
func (s *Session) Close() {
	s.mu.Lock()

	if s.closed {
		s.mu.Unlock()

		return
	}

	s.closed = true
	s.stopLocked()
	s.mu.Unlock()

	s.m.forget(s.id)
}

// await runs step until it hands out a file or fails, looking again every
// pollEvery while it says wait.
func (s *Session) await(ctx context.Context, step func() (*os.File, bool, error)) (*os.File, error) {
	for {
		file, wait, err := step()
		if !wait {
			return file, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// begin counts a request in. n >= 0 moves the playhead there and drops what
// is far behind it.
func (s *Session) begin(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.inflight++
	s.lastRequest = s.m.now()

	if n >= 0 && !s.closed {
		s.playhead = n
		s.trimLocked()
	}
}

// end counts a request out; idleness is measured from the last one to end,
// so a request waiting on a slow encode keeps its run alive.
func (s *Session) end() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.inflight--
	s.lastRequest = s.m.now()
}

// segmentStep hands out segment n, or says to wait, or (re)starts the run.
func (s *Session) segmentStep(n int, started *bool) (*os.File, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, false, ErrEnded
	}

	// 1. On disk and complete.
	current := s.run
	writing := current.live() && n >= current.start

	if s.exists(s.segmentName(n)) && (!writing || s.exists(s.segmentName(n+1))) {
		file, err := s.openFile(s.segmentName(n))

		return file, false, err
	}

	// 2. The encoder is on its way to n.
	if writing && n <= s.frontier(current)+aheadLimit {
		return nil, true, nil
	}

	// 3. A run that got past n's start and ended cleanly will not write it.
	if !current.live() && current != nil && !current.killed && n >= current.start {
		if current.failed {
			if *started {
				return nil, false, ErrFailed
			}
		} else {
			return nil, false, ErrNoSegment
		}
	}

	// 4. Behind the encoder, too far ahead of it, or nothing running. A
	// request whose own run another request replaced gives way rather than
	// restart again, so two requests far apart cannot kill each other's run
	// forever.
	if *started {
		return nil, false, ErrBusy
	}

	*started = true
	if err := s.startLocked(n); err != nil {
		return nil, false, err
	}

	return nil, true, nil
}

// initStep hands out init.mp4 once the segment after the run's first exists
// (ffmpeg has finished the init by then), or once the run ended.
func (s *Session) initStep(started *bool) (*os.File, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, false, ErrEnded
	}

	current := s.run
	if s.exists(InitName) && (!current.live() || s.exists(s.segmentName(current.start+1))) {
		file, err := s.openFile(InitName)

		return file, false, err
	}

	if current.live() {
		return nil, true, nil
	}

	if *started {
		return nil, false, ErrFailed
	}

	*started = true
	if err := s.startLocked(s.playhead); err != nil {
		return nil, false, err
	}

	return nil, true, nil
}

// subtitleStep hands out the extracted subtitle, waits for its run, or
// starts it.
func (s *Session) subtitleStep(index int, started *bool) (*os.File, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, false, ErrEnded
	}

	if s.exists(subtitleName(index)) {
		file, err := s.openFile(subtitleName(index))

		return file, false, err
	}

	extract := s.extracts[index]
	if extract.live() {
		return nil, true, nil
	}

	if *started {
		return nil, false, ErrFailed
	}

	*started = true
	if err := s.extractLocked(index); err != nil {
		return nil, false, err
	}

	return nil, true, nil
}

// startLocked starts the HLS run at segment n in place of the current one.
func (s *Session) startLocked(n int) error {
	// 1. A video transcode runs only on a slot; an idle session gave its
	// own back.
	if s.spec.Mode == ModeTranscode && !s.slot {
		if !s.m.acquire() {
			return ErrBusy
		}

		s.slot = true
	}

	// 2. One ffmpeg per session.
	s.killRunLocked()

	// 3. From n on the run writes afresh; an earlier run's files there could
	// be from another seek and would pass for complete.
	if err := s.ensureDir(); err != nil {
		return err
	}

	for _, at := range s.segments() {
		if at >= n {
			s.remove(s.segmentName(at))
		}
	}

	s.remove(InitName)
	s.remove(PlaylistName)

	// 4. Start on the item opened confined to its root.
	input, path, err := s.open()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoSegment, err)
	}
	defer input.Close()

	args, err := Args(s.spec, s.facts, s.encoder, Input(runtime.GOOS, path), n, s.dirPath())
	if err != nil {
		return err
	}

	proc, err := s.m.start(args, input)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrFailed, err)
	}

	started := &run{
		proc:  proc,
		start: n,
	}
	s.run = started

	go s.watch(started)

	return nil
}

// extractLocked starts the WebVTT extraction of subtitle stream index. ffmpeg
// writes a part file that is renamed once it exits cleanly, so a reader never
// sees a half-written subtitle.
func (s *Session) extractLocked(index int) error {
	if err := s.ensureDir(); err != nil {
		return err
	}

	input, path, err := s.open()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoSegment, err)
	}
	defer input.Close()

	part := filepath.Join(s.dirPath(), partName(index))

	args, err := SubtitleArgs(s.facts, Input(runtime.GOOS, path), index, part)
	if err != nil {
		return err
	}

	proc, err := s.m.start(args, input)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrFailed, err)
	}

	extract := &run{proc: proc}
	s.extracts[index] = extract

	go s.watchExtract(index, extract)

	return nil
}

// watch accounts for the run's exit unless a kill already did.
func (s *Session) watch(r *run) {
	<-r.proc.Done()

	s.mu.Lock()
	defer s.mu.Unlock()

	if !r.settled {
		s.settleLocked(r, r.proc.Err() != nil)
	}
}

func (s *Session) watchExtract(index int, r *run) {
	<-r.proc.Done()

	s.mu.Lock()
	defer s.mu.Unlock()

	if r.settled {
		return
	}

	r.settled = true
	r.failed = r.proc.Err() != nil

	if !r.failed && s.m.root.Rename(s.inDir(partName(index)), s.inDir(subtitleName(index))) != nil {
		r.failed = true
	}
}

// settleLocked records how r ended. A run that did not finish cleanly may
// have been writing its last segment, which goes.
func (s *Session) settleLocked(r *run, failed bool) {
	r.settled = true
	r.failed = failed

	if !r.killed && !r.failed {
		return
	}

	if last := s.frontier(r); last >= r.start && s.exists(s.segmentName(last)) {
		s.remove(s.segmentName(last))
	}
}

// killRunLocked kills the live HLS run, if any, and settles it.
func (s *Session) killRunLocked() {
	if !s.run.live() {
		return
	}

	s.run.killed = true
	s.run.proc.Kill()
	s.settleLocked(s.run, false)
}

// stopLocked kills every run, gives back the slot and removes the files.
func (s *Session) stopLocked() {
	s.killRunLocked()

	for _, extract := range s.extracts {
		if extract.live() {
			extract.killed = true
			extract.proc.Kill()
			extract.settled = true
		}
	}

	clear(s.extracts)

	if s.slot {
		s.slot = false
		s.m.release()
	}

	if s.hasDir {
		s.hasDir = false
		s.removeAll()
	}
}

// sweep closes the session once expired, stops it once idle, and otherwise
// keeps its files within bounds.
func (s *Session) sweep(now time.Time) {
	s.mu.Lock()

	if s.closed {
		s.mu.Unlock()

		return
	}

	if !now.Before(s.expires) {
		s.mu.Unlock()
		s.Close()

		return
	}

	defer s.mu.Unlock()

	if s.inflight == 0 && now.Sub(s.lastRequest) >= IdleAfter {
		s.stopLocked()

		return
	}

	s.trimLocked()
}

// trimLocked drops segments more than keepBehind behind the playhead, then
// stops a run whose files still pass the cap.
func (s *Session) trimLocked() {
	if !s.hasDir {
		return
	}

	for _, n := range s.segments() {
		if n < s.playhead-keepBehind {
			s.remove(s.segmentName(n))
		}
	}

	if s.run.live() && s.size() > s.m.maxBytes {
		s.killRunLocked()
	}
}

// frontier is the highest segment r has on disk, r.start-1 when none.
func (s *Session) frontier(r *run) int {
	highest := r.start - 1

	for _, n := range s.segments() {
		if n >= r.start {
			highest = max(highest, n)
		}
	}

	return highest
}

// segments lists the segment numbers in the session directory.
func (s *Session) segments() []int {
	entries, err := s.entries()
	if err != nil {
		return nil
	}

	numbers := []int{}

	for _, entry := range entries {
		raw, ok := strings.CutSuffix(entry.Name(), s.extension)
		if !ok {
			continue
		}

		if n, err := strconv.Atoi(raw); err == nil && strconv.Itoa(n) == raw {
			numbers = append(numbers, n)
		}
	}

	return numbers
}

// size is the bytes in the session directory.
func (s *Session) size() int64 {
	entries, err := s.entries()
	if err != nil {
		return 0
	}

	var total int64

	for _, entry := range entries {
		if info, err := entry.Info(); err == nil {
			total += info.Size()
		}
	}

	return total
}

func (s *Session) entries() ([]fs.DirEntry, error) {
	dir, err := s.m.root.Open(s.id)
	if err != nil {
		return nil, err
	}
	defer dir.Close()

	return dir.ReadDir(-1)
}

func (s *Session) ensureDir() error {
	if s.hasDir {
		return nil
	}

	if err := s.m.root.MkdirAll(s.id, 0o700); err != nil {
		return fmt.Errorf("%w: session dir: %w", ErrFailed, err)
	}

	s.hasDir = true

	return nil
}

func (s *Session) exists(name string) bool {
	if !s.hasDir {
		return false
	}

	_, err := s.m.root.Stat(s.inDir(name))

	return err == nil
}

func (s *Session) openFile(name string) (*os.File, error) {
	file, err := s.m.root.Open(s.inDir(name))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoSegment, err)
	}

	return file, nil
}

// remove and removeAll are best effort: a file still open elsewhere (Windows
// refuses to delete it) is retried by the next trim, and the whole cache is
// emptied on the next start.
func (s *Session) remove(name string) {
	_ = s.m.root.Remove(s.inDir(name))
}

func (s *Session) removeAll() {
	_ = s.m.root.RemoveAll(s.id)
}

func (s *Session) inDir(name string) string {
	return filepath.Join(s.id, name)
}

// dirPath is the session directory's absolute path, which ffmpeg writes to.
func (s *Session) dirPath() string {
	return filepath.Join(s.m.dir, s.id)
}

func (s *Session) segmentName(n int) string {
	return strconv.Itoa(n) + s.extension
}

func subtitleName(index int) string {
	return "sub" + strconv.Itoa(index) + ".vtt"
}

func partName(index int) string {
	return "sub" + strconv.Itoa(index) + ".part"
}

// specOf maps a stream grant's play onto a Spec. The mode follows the video
// codec: a play that copies the video is a remux even when it converts the
// audio. AAC with 0 channels keeps the source stream's layout, at most 8.
func specOf(play grant.Play, facts scan.Facts) (Spec, error) {
	if play.Mode == grant.ModeDirect {
		return Spec{}, fmt.Errorf("%w: direct play runs no ffmpeg", ErrInvalidSpec)
	}

	mode := ModeTranscode
	if play.Video.Codec == grant.VideoCopy {
		mode = ModeRemux
	}

	channels := play.Audio.Channels
	if play.Audio.Codec == grant.AudioAAC && channels == 0 {
		for _, stream := range facts.AudioStreams {
			if stream.Index == play.Audio.Index {
				channels = min(stream.Channels, 8)
			}
		}
	}

	return Spec{
		Mode:    mode,
		Segment: Segment(play.Segment),
		Video: VideoSpec{
			Codec:  VideoCodec(play.Video.Codec),
			Height: play.Video.Height,
			Kbps:   play.Video.Kbps,
		},
		Audio: AudioSpec{
			Index:    play.Audio.Index,
			Codec:    AudioCodec(play.Audio.Codec),
			Channels: channels,
			Kbps:     play.Audio.Kbps,
		},
	}, nil
}

// textSubtitles are the granted stream indexes that are embedded text
// subtitles, in grant order, each once.
func textSubtitles(facts scan.Facts, granted []int) []scan.SubtitleStream {
	streams := []scan.SubtitleStream{}

	for _, index := range granted {
		if !hasTextSubtitle(facts, index) {
			continue
		}

		if slices.ContainsFunc(streams, func(stream scan.SubtitleStream) bool { return stream.Index == index }) {
			continue
		}

		for _, stream := range facts.SubtitleStreams {
			if stream.Index == index {
				streams = append(streams, stream)
			}
		}
	}

	return streams
}

// randomID names a session directory; rand.Read never fails.
func randomID() string {
	raw := make([]byte, idBytes)
	_, _ = rand.Read(raw)

	return hex.EncodeToString(raw)
}
