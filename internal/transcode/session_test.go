package transcode

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/watchools/worker/internal/capability"
	"github.com/watchools/worker/internal/grant"
	"github.com/watchools/worker/internal/scan"
)

// fakeRun is one process the fake ffmpeg started.
type fakeRun struct {
	args  []string
	input *os.File
	// start is the -start_number, 0 when absent; dir is where it writes.
	start int
	dir   string
	// out is the subtitle output file of an extraction, empty for HLS.
	out string

	once   sync.Once
	done   chan struct{}
	err    error
	killed bool
	mu     sync.Mutex
}

func (r *fakeRun) Done() <-chan struct{} {
	return r.done
}

func (r *fakeRun) Err() error {
	return r.err
}

func (r *fakeRun) Kill() {
	r.mu.Lock()
	r.killed = true
	r.mu.Unlock()

	r.exit(errors.New("signal: killed"))
}

func (r *fakeRun) wasKilled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.killed
}

func (r *fakeRun) exit(err error) {
	r.once.Do(func() {
		r.err = err
		close(r.done)
	})
}

// write puts segment n of the run's extension on disk.
func (r *fakeRun) write(t *testing.T, name string, body string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// fakeFFmpeg is the injected Starter: it starts nothing and reports every
// run on started.
type fakeFFmpeg struct {
	mu      sync.Mutex
	runs    []*fakeRun
	started chan *fakeRun
	// fail makes the next start fail.
	fail error
}

func newFakeFFmpeg() *fakeFFmpeg {
	return &fakeFFmpeg{started: make(chan *fakeRun, 64)}
}

func (f *fakeFFmpeg) start(args []string, input *os.File) (Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.fail != nil {
		return nil, f.fail
	}

	run := &fakeRun{
		args:  args,
		input: input,
		done:  make(chan struct{}),
	}

	if at := slices.Index(args, "-start_number"); at >= 0 {
		run.start, _ = strconv.Atoi(args[at+1])
	}

	if at := slices.Index(args, "-hls_segment_filename"); at >= 0 {
		run.dir = filepath.Dir(args[at+1])
	} else {
		run.out = args[len(args)-1]
		run.dir = filepath.Dir(run.out)
	}

	f.runs = append(f.runs, run)
	f.started <- run

	return run, nil
}

func (f *fakeFFmpeg) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.runs)
}

func (f *fakeFFmpeg) next(t *testing.T) *fakeRun {
	t.Helper()

	select {
	case run := <-f.started:
		return run
	case <-time.After(5 * time.Second):
		t.Fatal("ffmpeg was never started")

		return nil
	}
}

// fakeClock is a settable clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

type sessionHarness struct {
	t       *testing.T
	ffmpeg  *fakeFFmpeg
	clock   *fakeClock
	manager *Manager
	item    string
	cache   string
}

func newSessionHarness(t *testing.T, encoders ...capability.Encoder) *sessionHarness {
	t.Helper()

	h := &sessionHarness{
		t:      t,
		ffmpeg: newFakeFFmpeg(),
		clock:  &fakeClock{now: time.Unix(1795900000, 0)},
		item:   filepath.Join(t.TempDir(), itemName),
		cache:  t.TempDir(),
	}

	if err := os.WriteFile(h.item, []byte("the item"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	h.manager = NewManager(Config{
		Encoders:  encoders,
		CacheRoot: h.cache,
		Start:     h.ffmpeg.start,
		Now:       h.clock.Now,
	})
	t.Cleanup(h.manager.Close)

	return h
}

func (h *sessionHarness) open() (*os.File, string, error) {
	file, err := os.Open(h.item)

	return file, h.item, err
}

func remuxPlay() grant.Play {
	return grant.Play{
		Mode:    grant.ModeRemux,
		Segment: grant.SegmentTS,
		Video:   grant.PlayVideo{Codec: grant.VideoCopy},
		Audio: grant.PlayAudio{
			Index:    1,
			Codec:    grant.AudioAAC,
			Channels: 2,
			Kbps:     192,
		},
	}
}

func transcodePlay() grant.Play {
	play := remuxPlay()
	play.Mode = grant.ModeTranscode
	play.Video = grant.PlayVideo{
		Codec:  grant.VideoH264,
		Height: 720,
		Kbps:   3600,
	}

	return play
}

func (h *sessionHarness) openSession(play grant.Play) *Session {
	h.t.Helper()

	session, err := h.tryOpen(play)
	if err != nil {
		h.t.Fatalf("Open: %v", err)
	}

	return session
}

func (h *sessionHarness) tryOpen(play grant.Play) (*Session, error) {
	facts := uhdHDR10()

	return h.manager.Open(Params{
		Play:    play,
		Facts:   &facts,
		Open:    h.open,
		Expires: h.clock.Now().Add(6 * time.Hour),
	})
}

// segment requests n on its own goroutine; the answer arrives on the
// returned channel.
type answer struct {
	body string
	err  error
}

func request(ctx context.Context, fetch func(context.Context) (*os.File, error)) <-chan answer {
	answers := make(chan answer, 1)

	go func() {
		file, err := fetch(ctx)
		if err != nil {
			answers <- answer{err: err}

			return
		}
		defer file.Close()

		body, err := io.ReadAll(file)
		answers <- answer{body: string(body), err: err}
	}()

	return answers
}

func segmentOf(session *Session, n int) func(context.Context) (*os.File, error) {
	return func(ctx context.Context) (*os.File, error) {
		return session.Segment(ctx, n)
	}
}

func await(t *testing.T, answers <-chan answer) answer {
	t.Helper()

	select {
	case got := <-answers:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("the request never answered")

		return answer{}
	}
}

func assertPending(t *testing.T, answers <-chan answer) {
	t.Helper()

	select {
	case got := <-answers:
		t.Fatalf("answered %+v before the segment was complete", got)
	case <-time.After(3 * pollEvery):
	}
}

func TestASegmentIsServedOnceTheNextExists(t *testing.T) {
	h := newSessionHarness(t)
	session := h.openSession(remuxPlay())

	// 1. The first request starts ffmpeg at segment 0 on the item's fd.
	answers := request(t.Context(), segmentOf(session, 0))
	run := h.ffmpeg.next(t)

	if run.start != 0 || run.input == nil {
		t.Fatalf("run start %d input %v, want 0 and the item file", run.start, run.input)
	}

	if runtime.GOOS != "windows" && !slices.Contains(run.args, UnixInput) {
		t.Fatalf("args %q do not read %s", run.args, UnixInput)
	}

	if at := slices.Index(run.args, "-protocol_whitelist"); at < 0 || run.args[at+1] != "file,pipe" {
		t.Fatalf("args %q lack -protocol_whitelist file,pipe", run.args)
	}

	if want := filepath.Join(h.cache, "hls"); filepath.Dir(run.dir) != want {
		t.Fatalf("session dir %s is not below %s", run.dir, want)
	}

	// 2. 0.ts alone may still be written; 1.ts proves it complete.
	run.write(t, "0.ts", "segment zero")
	assertPending(t, answers)

	run.write(t, "1.ts", "segment one, partial")

	if got := await(t, answers); got.err != nil || got.body != "segment zero" {
		t.Fatalf("segment 0 = %+v, want its bytes", got)
	}
}

func TestTheLastSegmentIsServedOnceFFmpegExits(t *testing.T) {
	h := newSessionHarness(t)
	session := h.openSession(remuxPlay())
	last := SegmentCount(uhdHDR10().Duration) - 1

	answers := request(t.Context(), segmentOf(session, last))
	run := h.ffmpeg.next(t)
	run.write(t, strconv.Itoa(last)+".ts", "the end")
	assertPending(t, answers)

	run.exit(nil)

	if got := await(t, answers); got.err != nil || got.body != "the end" {
		t.Fatalf("last segment = %+v, want its bytes", got)
	}

	if _, err := session.Segment(t.Context(), last+1); !errors.Is(err, ErrNoSegment) {
		t.Fatalf("segment past the end error = %v, want ErrNoSegment", err)
	}
}

func TestARequestFarAheadRestartsFFmpegThere(t *testing.T) {
	h := newSessionHarness(t)
	session := h.openSession(remuxPlay())

	first0 := request(t.Context(), segmentOf(session, 0))
	first := h.ffmpeg.next(t)

	for n := range 4 {
		first.write(t, strconv.Itoa(n)+".ts", strconv.Itoa(n))
	}

	await(t, first0)

	// 1. Within four segments of the encoder (at 3): wait, no restart. The
	// player drops that request when it seeks, as a real one does.
	nearCtx, dropNear := context.WithCancel(t.Context())
	near := request(nearCtx, segmentOf(session, 7))
	assertPending(t, near)

	if h.ffmpeg.count() != 1 {
		t.Fatalf("a request 4 ahead started %d runs, want 1", h.ffmpeg.count())
	}

	dropNear()

	if got := await(t, near); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("dropped request = %+v, want context.Canceled", got)
	}

	// 2. Further ahead: the run is killed and a new one starts there.
	far := request(t.Context(), segmentOf(session, 12))
	second := h.ffmpeg.next(t)

	if !first.wasKilled() || second.start != 12 {
		t.Fatalf("first killed %v, second start %d; want a kill and start 12", first.wasKilled(), second.start)
	}

	second.write(t, "12.ts", "twelve")
	second.write(t, "13.ts", "thirteen")

	if got := await(t, far); got.body != "twelve" {
		t.Fatalf("segment 12 = %+v", got)
	}

	// 3. A complete segment of the earlier run is served without a restart.
	if got := await(t, request(t.Context(), segmentOf(session, 2))); got.body != "2" {
		t.Fatalf("segment 2 = %+v, want the earlier run's bytes", got)
	}

	if h.ffmpeg.count() != 2 {
		t.Fatalf("runs = %d, want 2", h.ffmpeg.count())
	}

	// 4. Behind the new run and missing: restart there.
	_ = request(t.Context(), segmentOf(session, 5))
	if third := h.ffmpeg.next(t); third.start != 5 || !second.wasKilled() {
		t.Fatalf("third start %d, second killed %v; want 5 and a kill", third.start, second.wasKilled())
	}
}

func TestAKilledRunsLastSegmentIsDropped(t *testing.T) {
	h := newSessionHarness(t)
	session := h.openSession(remuxPlay())

	_ = request(t.Context(), segmentOf(session, 0))
	first := h.ffmpeg.next(t)
	first.write(t, "0.ts", "0")
	first.write(t, "1.ts", "partial")

	_ = request(t.Context(), segmentOf(session, 6))
	h.ffmpeg.next(t)

	if _, err := os.Stat(filepath.Join(first.dir, "1.ts")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the killed run's partial 1.ts is still there: %v", err)
	}

	if _, err := os.Stat(filepath.Join(first.dir, "0.ts")); err != nil {
		t.Fatalf("the complete 0.ts went: %v", err)
	}
}

func TestAFailedRunAnswersErrFailed(t *testing.T) {
	h := newSessionHarness(t)
	session := h.openSession(remuxPlay())

	answers := request(t.Context(), segmentOf(session, 3))
	h.ffmpeg.next(t).exit(errors.New("exit status 1"))

	if got := await(t, answers); !errors.Is(got.err, ErrFailed) {
		t.Fatalf("error = %v, want ErrFailed", got.err)
	}
}

func TestAnIdleSessionIsKilledAndItsDirRemoved(t *testing.T) {
	h := newSessionHarness(t)
	session := h.openSession(remuxPlay())

	answers := request(t.Context(), segmentOf(session, 0))
	run := h.ffmpeg.next(t)
	run.write(t, "0.ts", "0")
	run.write(t, "1.ts", "1")
	await(t, answers)

	// 1. Just under a minute: still running.
	h.clock.advance(IdleAfter - time.Second)
	h.manager.sweep()

	if run.wasKilled() {
		t.Fatal("killed before a minute without a request")
	}

	// 2. A minute: killed, segments gone.
	h.clock.advance(time.Second)
	h.manager.sweep()

	if !run.wasKilled() {
		t.Fatal("still running after a minute without a request")
	}

	if _, err := os.Stat(run.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session dir after idle: %v, want it removed", err)
	}

	// 3. The session itself lives on: the next request starts a new run.
	_ = request(t.Context(), segmentOf(session, 2))
	if again := h.ffmpeg.next(t); again.start != 2 {
		t.Fatalf("restart after idle at %d, want 2", again.start)
	}
}

func TestCloseAndExpiryKillTheRun(t *testing.T) {
	h := newSessionHarness(t)

	closed := h.openSession(remuxPlay())
	_ = request(t.Context(), segmentOf(closed, 0))
	first := h.ffmpeg.next(t)

	closed.Close()

	if !first.wasKilled() {
		t.Fatal("Close left ffmpeg running")
	}

	if _, err := closed.Segment(t.Context(), 0); !errors.Is(err, ErrEnded) {
		t.Fatalf("Segment after Close = %v, want ErrEnded", err)
	}

	expiring := h.openSession(remuxPlay())
	_ = request(t.Context(), segmentOf(expiring, 0))
	second := h.ffmpeg.next(t)

	// Requests keep it from idling; the expiry ends it anyway.
	for range 6 * 60 {
		h.clock.advance(time.Minute)

		if second.wasKilled() {
			break
		}

		_ = request(t.Context(), segmentOf(expiring, 0))
		h.manager.sweep()
	}

	if !second.wasKilled() {
		t.Fatal("the session outlived its expiry")
	}
}

func TestManagerCloseKillsEveryRun(t *testing.T) {
	h := newSessionHarness(t)
	session := h.openSession(remuxPlay())

	_ = request(t.Context(), segmentOf(session, 0))
	run := h.ffmpeg.next(t)

	h.manager.Close()

	if !run.wasKilled() {
		t.Fatal("Manager.Close left ffmpeg running")
	}

	if _, err := h.tryOpen(remuxPlay()); !errors.Is(err, ErrEnded) {
		t.Fatalf("Open after Close = %v, want ErrEnded", err)
	}
}

func TestVideoTranscodesAreCappedByTheSlots(t *testing.T) {
	h := newSessionHarness(t, videotoolbox)
	h.manager.slots = 2

	first := h.openSession(transcodePlay())
	h.openSession(transcodePlay())

	if _, err := h.tryOpen(transcodePlay()); !errors.Is(err, ErrBusy) {
		t.Fatalf("third transcode = %v, want ErrBusy", err)
	}

	// A remux takes no slot.
	h.openSession(remuxPlay())

	// Closing one frees its slot.
	first.Close()
	h.openSession(transcodePlay())
}

func TestSlotsFollowTheMeasuredEncoders(t *testing.T) {
	cases := []struct {
		name     string
		encoders []capability.Encoder
		want     int
	}{
		{"a hardware encoder", []capability.Encoder{videotoolbox, x264}, 3},
		{"software only", []capability.Encoder{x264}, 1},
		{"no encoder", nil, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSessionHarness(t, tc.encoders...)

			if h.manager.slots != tc.want {
				t.Fatalf("slots = %d, want %d", h.manager.slots, tc.want)
			}
		})
	}

	h := newSessionHarness(t)
	if _, err := h.tryOpen(transcodePlay()); !errors.Is(err, ErrBusy) && !errors.Is(err, ErrNoEncoder) {
		t.Fatalf("transcode without an encoder = %v, want a refusal", err)
	}

	h.openSession(remuxPlay())
}

func TestAnIdleTranscodeGivesBackItsSlot(t *testing.T) {
	h := newSessionHarness(t, x264)

	idle := h.openSession(transcodePlay())

	if _, err := h.tryOpen(transcodePlay()); !errors.Is(err, ErrBusy) {
		t.Fatalf("second transcode on one slot = %v, want ErrBusy", err)
	}

	h.clock.advance(IdleAfter)
	h.manager.sweep()

	h.openSession(transcodePlay())

	// The idle one has lost its slot: it is busy until one frees.
	if _, err := idle.Segment(t.Context(), 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("resumed idle transcode = %v, want ErrBusy", err)
	}
}

func TestSegmentsFarBehindThePlayheadAreDeleted(t *testing.T) {
	h := newSessionHarness(t)
	session := h.openSession(remuxPlay())

	_ = request(t.Context(), segmentOf(session, 0))
	run := h.ffmpeg.next(t)

	for n := range 32 {
		run.write(t, strconv.Itoa(n)+".ts", "x")
	}

	if got := await(t, request(t.Context(), segmentOf(session, 30))); got.err != nil {
		t.Fatalf("segment 30: %v", got.err)
	}

	for n, want := range map[int]bool{9: false, 10: true, 31: true} {
		_, err := os.Stat(filepath.Join(run.dir, strconv.Itoa(n)+".ts"))
		if kept := err == nil; kept != want {
			t.Fatalf("segment %d kept = %v, want %v", n, kept, want)
		}
	}
}

func TestARunOverTheCacheCapIsStopped(t *testing.T) {
	h := newSessionHarness(t)
	h.manager.maxBytes = 1000
	session := h.openSession(remuxPlay())

	answers := request(t.Context(), segmentOf(session, 0))
	run := h.ffmpeg.next(t)
	run.write(t, "0.ts", "0")
	run.write(t, "1.ts", "1")
	await(t, answers)

	for n := 2; n < 6; n++ {
		run.write(t, strconv.Itoa(n)+".ts", string(make([]byte, 300)))
	}

	h.manager.sweep()

	if !run.wasKilled() {
		t.Fatal("a run past the cap still runs")
	}
}

func TestOpenRefusesWhatCannotPlay(t *testing.T) {
	h := newSessionHarness(t, x264)

	noAudio := remuxPlay()
	noAudio.Audio.Index = 9

	hevc := transcodePlay()
	hevc.Video.Codec = grant.VideoHEVC

	direct := remuxPlay()
	direct.Mode = grant.ModeDirect

	cases := map[string]struct {
		play  grant.Play
		facts *scan.Facts
		want  error
	}{
		"unknown facts":          {remuxPlay(), nil, ErrUnknownFacts},
		"no such audio stream":   {noAudio, new(uhdHDR10()), ErrInvalidSpec},
		"no encoder for hevc":    {hevc, new(uhdHDR10()), ErrNoEncoder},
		"direct plays no ffmpeg": {direct, new(uhdHDR10()), ErrInvalidSpec},
		"no duration": {remuxPlay(), func() *scan.Facts {
			facts := uhdHDR10()
			facts.Duration = 0

			return &facts
		}(), ErrUnknownFacts},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := h.manager.Open(Params{
				Play:    tc.play,
				Facts:   tc.facts,
				Open:    h.open,
				Expires: h.clock.Now().Add(time.Hour),
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Open = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestThePlayMapsOntoTheSpec(t *testing.T) {
	facts := uhdHDR10()

	// An audio-only conversion is a remux, whatever the mode says.
	audioOnly := remuxPlay()
	audioOnly.Mode = grant.ModeTranscode

	// AAC with 0 channels keeps the source layout.
	sourceLayout := remuxPlay()
	sourceLayout.Audio.Index = 2
	sourceLayout.Audio.Channels = 0

	cases := map[string]struct {
		play grant.Play
		want Spec
	}{
		"audio only": {audioOnly, remux()},
		"source layout": {sourceLayout, Spec{
			Mode:    ModeRemux,
			Segment: SegmentTS,
			Video:   VideoSpec{Codec: VideoCopy},
			Audio:   AudioSpec{Index: 2, Codec: AudioAAC, Channels: 6, Kbps: 192},
		}},
		"transcode": {transcodePlay(), transcode720p(VideoH264, SegmentTS)},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := specOf(tc.play, facts)
			if err != nil || got != tc.want {
				t.Fatalf("specOf = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestEmbeddedTextSubtitlesAreExtractedOnce(t *testing.T) {
	h := newSessionHarness(t)

	play := remuxPlay()
	play.Subs = []int{4, 3}
	session := h.openSession(play)

	// 1. The image subtitle (4) is not listed; the text one (3) is.
	listed := session.Subtitles()
	if len(listed) != 1 || listed[0].Index != 3 {
		t.Fatalf("Subtitles = %+v, want only stream 3", listed)
	}

	// 2. The first request extracts it to WebVTT.
	subtitle := func(ctx context.Context) (*os.File, error) {
		return session.Subtitle(ctx, 0)
	}

	answers := request(t.Context(), subtitle)
	run := h.ffmpeg.next(t)

	if at := slices.Index(run.args, "-map"); at < 0 || run.args[at+1] != "0:3" || run.input == nil {
		t.Fatalf("extraction args %q, want -map 0:3 on the item fd", run.args)
	}

	if err := os.WriteFile(run.out, []byte("WEBVTT\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	assertPending(t, answers)
	run.exit(nil)

	if got := await(t, answers); got.err != nil || got.body != "WEBVTT\n" {
		t.Fatalf("subtitle = %+v, want the extracted file", got)
	}

	// 3. Later requests read the file without a second run.
	if got := await(t, request(t.Context(), subtitle)); got.body != "WEBVTT\n" || h.ffmpeg.count() != 1 {
		t.Fatalf("second subtitle = %+v after %d runs, want the same file and 1 run", got, h.ffmpeg.count())
	}

	if _, err := session.Subtitle(t.Context(), 1); !errors.Is(err, ErrNoSegment) {
		t.Fatalf("unlisted subtitle = %v, want ErrNoSegment", err)
	}
}

func TestFMP4InitIsServedOnceTheFirstSegmentIsComplete(t *testing.T) {
	h := newSessionHarness(t)

	play := remuxPlay()
	play.Segment = grant.SegmentFMP4
	session := h.openSession(play)

	answers := request(t.Context(), session.Init)
	run := h.ffmpeg.next(t)
	run.write(t, InitName, "moov")
	run.write(t, "0.m4s", "0")
	assertPending(t, answers)

	run.write(t, "1.m4s", "1")

	if got := await(t, answers); got.err != nil || got.body != "moov" {
		t.Fatalf("init = %+v, want its bytes", got)
	}

	ts := h.openSession(remuxPlay())
	if _, err := ts.Init(t.Context()); !errors.Is(err, ErrNoSegment) {
		t.Fatalf("init of a ts session = %v, want ErrNoSegment", err)
	}
}

// TestRealFFmpegWritesAPlayableSegment runs the real ffmpeg on a generated
// 5 s clip handed over as fd 3.
func TestRealFFmpegWritesAPlayableSegment(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the real ffmpeg")
	}

	if runtime.GOOS == "windows" {
		t.Skip("fd input is Unix only")
	}

	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg on PATH")
	}

	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("no ffprobe on PATH")
	}

	// 1. A 5 s h264 + aac clip.
	clip := filepath.Join(t.TempDir(), itemName)
	generate := exec.CommandContext(t.Context(), ffmpeg,
		"-hide_banner", "-nostdin", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=5",
		"-c:v", "libx264", "-g", "25", "-pix_fmt", "yuv420p",
		"-c:a", "aac",
		"-f", "matroska", clip,
	)

	if out, err := generate.CombinedOutput(); err != nil {
		t.Fatalf("generate the clip: %v\n%s", err, out)
	}

	// 2. A remux session on the real Starter.
	manager := NewManager(Config{
		CacheRoot: t.TempDir(),
		Now:       time.Now,
	})
	t.Cleanup(manager.Close)

	facts := scan.Facts{
		Duration:   5,
		VideoCodec: "h264",
		Width:      640,
		Height:     360,
		FrameRate:  25,
		AudioStreams: []scan.AudioStream{
			{Index: 1, Codec: "aac", Channels: 1},
		},
	}

	session, err := manager.Open(Params{
		Play:  remuxPlay(),
		Facts: &facts,
		Open: func() (*os.File, string, error) {
			file, err := os.Open(clip)

			return file, clip, err
		},
		Expires: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	segment, err := session.Segment(ctx, 0)
	if err != nil {
		t.Fatalf("Segment(0): %v", err)
	}
	defer segment.Close()

	// 3. ffprobe reads a video and an audio stream out of it.
	probe := exec.CommandContext(ctx, ffprobe,
		"-v", "error",
		"-show_entries", "stream=codec_type",
		"-of", "csv=p=0",
		segment.Name(),
	)

	out, err := probe.Output()
	if err != nil {
		t.Fatalf("ffprobe seg/0.ts: %v", err)
	}

	if got := string(out); got != "video\naudio\n" {
		t.Fatalf("seg/0.ts streams = %q, want video and audio", got)
	}
}
