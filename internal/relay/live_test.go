package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/watchools/worker/internal/capability"
	"github.com/watchools/worker/internal/scan"
	"github.com/watchools/worker/internal/transcode"
)

const streamID = "1234"

var x264 = capability.Encoder{Name: "libx264", Codec: "h264", FPS1080p: 120}

// syncBuffer is a log sink the run goroutines write while a test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// connCounter wraps the policy's dial and counts the upstream connections
// open at once, as the worker side sees them.
type connCounter struct {
	mu   sync.Mutex
	open int
	max  int
}

func (c *connCounter) wrap(inner DialFunc) DialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := inner(ctx, network, address)
		if err != nil {
			return nil, err
		}

		c.mu.Lock()
		c.open++
		c.max = max(c.max, c.open)
		c.mu.Unlock()

		return &countedConn{Conn: conn, counter: c}, nil
	}
}

func (c *connCounter) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.open, c.max
}

type countedConn struct {
	net.Conn
	counter *connCounter
	once    sync.Once
}

func (c *countedConn) Close() error {
	c.once.Do(func() {
		c.counter.mu.Lock()
		c.counter.open--
		c.counter.mu.Unlock()
	})

	return c.Conn.Close()
}

// fakeLiveFFmpeg stands in for ffmpeg: each run reads its stdin until EOF or
// a kill and writes the segments a test asks for.
type fakeLiveFFmpeg struct {
	mu      sync.Mutex
	runs    []*fakeLiveRun
	exitErr error
}

type fakeLiveRun struct {
	args  []string
	dir   string
	stdin *os.File
	done  chan struct{}

	mu     sync.Mutex
	head   []byte
	read   int
	killed bool
	err    error
}

func (f *fakeLiveFFmpeg) start(args []string, stdin *os.File) (transcode.Process, error) {
	run := &fakeLiveRun{
		args:  args,
		dir:   filepath.Dir(args[len(args)-1]),
		stdin: stdin,
		done:  make(chan struct{}),
	}

	f.mu.Lock()
	f.runs = append(f.runs, run)
	exitErr := f.exitErr
	f.mu.Unlock()

	go func() {
		buf := make([]byte, 32<<10)

		for {
			n, err := stdin.Read(buf)

			run.mu.Lock()
			run.read += n
			if len(run.head) < 64<<10 {
				run.head = append(run.head, buf[:n]...)
			}
			killed := run.killed
			run.mu.Unlock()

			if err != nil {
				if !killed {
					run.err = exitErr
				}

				_ = stdin.Close()
				close(run.done)

				return
			}
		}
	}()

	return run, nil
}

func (f *fakeLiveFFmpeg) started() []*fakeLiveRun {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.runs)
}

func (r *fakeLiveRun) Done() <-chan struct{} {
	return r.done
}

func (r *fakeLiveRun) Err() error {
	return r.err
}

func (r *fakeLiveRun) Kill() {
	r.mu.Lock()
	r.killed = true
	r.mu.Unlock()

	_ = r.stdin.Close()
	<-r.done
}

func (r *fakeLiveRun) wasKilled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.killed
}

func (r *fakeLiveRun) exited() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// readBytes waits until the run read at least n bytes and returns its head.
func (r *fakeLiveRun) readBytes(t *testing.T, n int) []byte {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for time.Now().Before(deadline) {
		r.mu.Lock()
		read, head := r.read, slices.Clone(r.head)
		r.mu.Unlock()

		if read >= n {
			return head
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("ffmpeg read fewer than %d bytes", n)

	return nil
}

// writeSegment writes segment i as ffmpeg does: the file opens, and the
// segment before it enters the playlist.
func (r *fakeLiveRun) writeSegment(t *testing.T, i int) {
	t.Helper()

	name := strconv.Itoa(i)
	if err := os.WriteFile(filepath.Join(r.dir, name+".ts"), []byte("segment "+name), 0o600); err != nil {
		t.Fatalf("write segment: %v", err)
	}

	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-PLAYLIST-TYPE:EVENT\n"
	for done := range i {
		playlist += "#EXTINF:4.000000,\n" + strconv.Itoa(done) + ".ts\n"
	}

	if err := os.WriteFile(filepath.Join(r.dir, transcode.PlaylistName), []byte(playlist), 0o600); err != nil {
		t.Fatalf("write playlist: %v", err)
	}
}

type liveHarness struct {
	*harness
	ffmpeg *fakeLiveFFmpeg
	conns  *connCounter
	logs   *syncBuffer
	handle *Live

	probeMu sync.Mutex
	codec   string
	heads   [][]byte
}

// headBytes is the probe head of a test channel: 16 TS packets.
const headBytes = 16 * 188

func newLiveHarness(t *testing.T) *liveHarness {
	t.Helper()

	lh := &liveHarness{
		ffmpeg: &fakeLiveFFmpeg{},
		conns:  &connCounter{},
		logs:   &syncBuffer{},
		codec:  "h264",
	}

	lh.harness = newHarnessWith(t, func(h *harness) LiveHandler {
		policy := h.net.policy(false)
		policy.Dial = lh.conns.wrap(policy.Dial)

		lh.handle = NewLive(LiveConfig{
			Policy:    policy,
			CacheRoot: t.TempDir(),
			Encoders: []capability.Encoder{
				x264,
			},
			Start:  lh.ffmpeg.start,
			Probe:  lh.probe,
			Now:    h.clock,
			Logger: log.New(lh.logs, "", 0),
		})
		lh.handle.headBytes = headBytes
		lh.handle.wait = time.Second

		return lh.handle
	})
	lh.respond = serveChannel

	return lh
}

// probed is every head the probe was given.
func (lh *liveHarness) probed() [][]byte {
	lh.probeMu.Lock()
	defer lh.probeMu.Unlock()

	return slices.Clone(lh.heads)
}

func (lh *liveHarness) probe(_ context.Context, head []byte) (scan.Facts, error) {
	lh.probeMu.Lock()
	defer lh.probeMu.Unlock()

	lh.heads = append(lh.heads, slices.Clone(head))

	return scan.Facts{
		VideoCodec: lh.codec,
		Width:      1280,
		Height:     720,
		FrameRate:  25,
	}, nil
}

// tsPacket is TS packet i: the sync byte, then i as text, padded.
func tsPacket(i int) []byte {
	packet := make([]byte, 188)
	packet[0] = 0x47
	copy(packet[1:], strconv.Itoa(i))

	return packet
}

// serveChannel is a live channel: the probe head at once, then a packet
// every few milliseconds until the worker hangs up.
func serveChannel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "video/mp2t")

	for i := 0; ; i++ {
		if _, err := w.Write(tsPacket(i)); err != nil {
			return
		}

		if i < 32 {
			continue
		}

		w.(http.Flusher).Flush()

		select {
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (lh *liveHarness) postLive(relayURL string, body map[string]string) *http.Response {
	lh.t.Helper()

	raw, err := json.Marshal(body)
	if err != nil {
		lh.t.Fatalf("Marshal: %v", err)
	}

	resp, err := http.Post(relayURL+"/live", "application/json", bytes.NewReader(raw))
	if err != nil {
		lh.t.Fatalf("POST live: %v", err)
	}

	lh.t.Cleanup(func() { _ = resp.Body.Close() })

	return resp
}

// startChannel opens an Xtream session, starts stream_id and returns the
// relay_url, the hls_url and the run.
func (lh *liveHarness) startChannel() (string, string, *fakeLiveRun) {
	lh.t.Helper()

	relayURL := lh.open(xtream())

	return relayURL, lh.switchTo(relayURL, streamID), lh.lastRun()
}

func (lh *liveHarness) switchTo(relayURL, id string) string {
	lh.t.Helper()

	resp := lh.postLive(relayURL, map[string]string{"stream_id": id})
	assertStatus(lh.t, resp, http.StatusOK)

	var answer struct {
		HLSURL string `json:"hls_url"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		lh.t.Fatalf("decode: %v", err)
	}

	return answer.HLSURL
}

func (lh *liveHarness) lastRun() *fakeLiveRun {
	lh.t.Helper()

	runs := lh.ffmpeg.started()
	if len(runs) == 0 {
		lh.t.Fatal("no ffmpeg started")
	}

	return runs[len(runs)-1]
}

// assertClean fails when a log line carries the login, the panel or the
// relay token.
func (lh *liveHarness) assertClean(relayURL string) {
	lh.t.Helper()

	logs := lh.logs.String() + lh.harness.logs.String()
	for _, secret := range []string{
		username,
		password,
		"panel.example.test",
		"epg.example.test",
		"http",
		strings.TrimPrefix(relayURL, lh.http.URL+"/v1/r/"),
	} {
		if strings.Contains(logs, secret) {
			lh.t.Fatalf("logs carry %q:\n%s", secret, logs)
		}
	}
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

func TestLiveFetchesTheXtreamChannelAndPipesItIntoFFmpeg(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL, hlsURL, run := lh.startChannel()

	if hlsURL != relayURL+"/live/0/master.m3u8" {
		t.Fatalf("hls_url = %q, want %s/live/0/master.m3u8", hlsURL, relayURL)
	}

	// 1. The worker built the URL itself, with the session's login and UA.
	seen := lh.seen()
	if len(seen) != 1 || seen[0].host != "panel.example.test:8080" ||
		seen[0].path != "/live/"+username+"/"+password+"/"+streamID+".ts" {
		t.Fatalf("upstream saw %+v, want the channel's .ts", seen)
	}

	if seen[0].header.Get("User-Agent") != agent {
		t.Fatalf("User-Agent = %q, want the session's", seen[0].header.Get("User-Agent"))
	}

	// 2. ffmpeg reads its stdin only and gets the head the probe saw, then
	// the rest.
	if !slices.Contains(run.args, transcode.LiveInput) || !slices.Contains(run.args, "copy") {
		t.Fatalf("args = %q, want a copy from pipe:0", run.args)
	}

	for _, arg := range run.args {
		if strings.Contains(arg, "http") || strings.Contains(arg, username) || strings.Contains(arg, password) {
			t.Fatalf("argument %q hands ffmpeg the upstream", arg)
		}
	}

	head, heads := run.readBytes(t, 2*headBytes), lh.probed()
	if len(heads) != 1 || len(heads[0]) != headBytes || !bytes.Equal(head[:headBytes], heads[0]) ||
		!bytes.Equal(head[headBytes:headBytes+188], tsPacket(headBytes/188)) {
		t.Fatal("ffmpeg did not get the probed head replayed, then the stream")
	}

	lh.assertClean(relayURL)
}

func TestLiveRefusesABadStreamIDBeforeAnyFetch(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL := lh.open(xtream())

	for _, id := range []string{
		"",
		"12a",
		"../1",
		"1/2",
		"-1",
		"1.ts",
		"１２",
	} {
		assertError(t, lh.postLive(relayURL, map[string]string{"stream_id": id}), http.StatusBadRequest,
			"invalid_stream")
	}

	assertError(t, lh.postLive(relayURL, map[string]string{"entry_url": "http://epg.example.test/1.ts"}),
		http.StatusBadRequest, "invalid_request")

	if len(lh.seen()) != 0 || len(lh.ffmpeg.started()) != 0 {
		t.Fatalf("a refused body reached upstream: %v", lh.seen())
	}
}

func TestLiveFetchesAnM3UEntryOnAPublicHostOnly(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL := lh.open(m3u(""))

	resp := lh.postLive(relayURL, map[string]string{"entry_url": "http://epg.example.test/ch/9.ts?token=entry-5c"})
	assertStatus(t, resp, http.StatusOK)

	if seen := lh.seen(); len(seen) != 1 || seen[0].host != "epg.example.test" || seen[0].path != "/ch/9.ts" {
		t.Fatalf("upstream saw %+v, want the entry", seen)
	}

	assertError(t, lh.postLive(relayURL, map[string]string{"entry_url": "http://private.example.test/1.ts"}),
		http.StatusForbidden, "blocked_address")

	for _, entry := range []string{
		"file:///etc/passwd",
		"rtmp://epg.example.test/live",
		"http://u:p@epg.example.test/1.ts",
		"/relative.ts",
	} {
		assertError(t, lh.postLive(relayURL, map[string]string{"entry_url": entry}), http.StatusBadRequest,
			"invalid_entry")
	}

	assertError(t, lh.postLive(relayURL, map[string]string{"stream_id": "1"}), http.StatusBadRequest,
		"invalid_request")

	if runs := lh.ffmpeg.started(); len(runs) != 1 {
		t.Fatalf("ffmpeg started %d times, want once for the public entry", len(runs))
	}

	if strings.Contains(lh.logs.String(), "entry-5c") {
		t.Fatalf("logs carry the entry token:\n%s", lh.logs.String())
	}

	lh.assertClean(relayURL)
}

func TestLiveServesThePlaylistsAndCompleteSegmentsOnly(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL, hlsURL, run := lh.startChannel()
	base := strings.TrimSuffix(hlsURL, "master.m3u8")

	master := lh.do(http.MethodGet, hlsURL)
	assertStatus(t, master, http.StatusOK)

	if body := readAll(t, master); !strings.Contains(body, "#EXT-X-STREAM-INF:") ||
		!strings.HasSuffix(body, "index.m3u8\n") {
		t.Fatalf("master = %q, want one variant at index.m3u8", body)
	}

	// 1. Segment 0 is being written: neither listed nor served.
	run.writeSegment(t, 0)
	assertError(t, lh.do(http.MethodGet, base+"seg/0.ts"), http.StatusNotFound, "not_found")

	// 2. Segment 1 opened, so 0 is complete.
	run.writeSegment(t, 1)

	variant := lh.do(http.MethodGet, base+"index.m3u8")
	assertStatus(t, variant, http.StatusOK)

	if got := variant.Header.Get("Content-Type"); got != "application/vnd.apple.mpegurl" {
		t.Fatalf("Content-Type = %q", got)
	}

	body := readAll(t, variant)
	if !strings.Contains(body, "#EXT-X-PLAYLIST-TYPE:EVENT\n") ||
		!strings.Contains(body, "#EXTINF:4.000000,\nseg/0.ts\n") ||
		strings.Contains(body, "seg/1.ts") || strings.Contains(body, "#EXT-X-ENDLIST") {
		t.Fatalf("variant = %q, want segment 0 alone", body)
	}

	segment := lh.do(http.MethodGet, base+"seg/0.ts")
	assertStatus(t, segment, http.StatusOK)

	if got := readAll(t, segment); got != "segment 0" || segment.Header.Get("Content-Type") != "video/mp2t" {
		t.Fatalf("segment = %q (%s)", got, segment.Header.Get("Content-Type"))
	}

	assertError(t, lh.do(http.MethodGet, base+"seg/1.ts"), http.StatusNotFound, "not_found")

	for _, rest := range []string{
		"seg/-1.ts",
		"seg/01.ts",
		"seg/0.m4s",
		"ffmpeg.m3u8",
	} {
		if resp := lh.do(http.MethodGet, base+rest); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", rest, resp.StatusCode)
		}
	}

	assertError(t, lh.do(http.MethodGet, relayURL+"/live/7/master.m3u8"), http.StatusNotFound, "not_found")
}

func TestTheVariantWaitsForTheFirstSegment(t *testing.T) {
	lh := newLiveHarness(t)
	_, hlsURL, run := lh.startChannel()

	go func() {
		time.Sleep(100 * time.Millisecond)
		run.writeSegment(t, 1)
	}()

	variant := lh.do(http.MethodGet, strings.TrimSuffix(hlsURL, "master.m3u8")+"index.m3u8")
	assertStatus(t, variant, http.StatusOK)

	if body := readAll(t, variant); !strings.Contains(body, "seg/0.ts") {
		t.Fatalf("variant = %q, want the first segment once it was complete", body)
	}
}

func TestASecondChannelClosesTheFirstUpstreamBeforeOpeningTheNext(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL, first, firstRun := lh.startChannel()
	firstRun.readBytes(t, 2*headBytes)

	second := lh.switchTo(relayURL, "5678")

	if second != relayURL+"/live/1/master.m3u8" {
		t.Fatalf("hls_url = %q, want live/1", second)
	}

	if !firstRun.wasKilled() || !firstRun.exited() {
		t.Fatal("the first channel's ffmpeg still runs")
	}

	if open, most := lh.conns.counts(); open != 1 || most != 1 {
		t.Fatalf("upstream connections: %d open, %d at once; want 1 and never 2", open, most)
	}

	if seen := lh.seen(); len(seen) != 2 || !strings.HasSuffix(seen[1].path, "/5678.ts") {
		t.Fatalf("upstream saw %+v, want the second channel", seen)
	}

	assertError(t, lh.do(http.MethodGet, first), http.StatusNotFound, "not_found")
	assertStatus(t, lh.do(http.MethodGet, second), http.StatusOK)

	if _, err := os.Stat(firstRun.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the first channel's files stayed: %v", err)
	}
}

func TestAnIdleChannelIsKilledAndTheSessionStartsAgain(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL, hlsURL, run := lh.startChannel()
	run.readBytes(t, headBytes)

	// 1. A request within 12 s keeps it.
	lh.advance(11 * time.Second)
	assertStatus(t, lh.do(http.MethodGet, hlsURL), http.StatusOK)
	lh.advance(11 * time.Second)
	lh.handle.sweep()

	if run.wasKilled() {
		t.Fatal("a channel with a request 11 s ago was killed")
	}

	// 2. 12 s without one ends it, upstream included.
	lh.advance(time.Second)
	lh.handle.sweep()

	if !run.wasKilled() {
		t.Fatal("a channel idle for 12 s still runs")
	}

	if open, _ := lh.conns.counts(); open != 0 {
		t.Fatalf("%d upstream connections open after the idle kill", open)
	}

	assertError(t, lh.do(http.MethodGet, hlsURL), http.StatusNotFound, "not_found")

	// 3. The session lives on: the app starts the channel again.
	if again := lh.switchTo(relayURL, streamID); again != relayURL+"/live/1/master.m3u8" {
		t.Fatalf("hls_url = %q, want live/1", again)
	}
}

func TestAChannelStillOpeningIsNeverIdleStopped(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL := lh.open(xtream())

	// 1. The upstream holds the head back while the idle clock runs past 12 s.
	gate := make(chan struct{})
	lh.respond = func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}

		serveChannel(w, r)
	}

	answer := make(chan *http.Response, 1)

	go func() {
		answer <- lh.postLive(relayURL, map[string]string{"stream_id": streamID})
	}()

	eventually(t, "the upstream request", func() bool { return len(lh.seen()) == 1 })

	lh.advance(LiveIdleAfter + time.Second)
	lh.handle.sweep()
	close(gate)

	resp := <-answer
	assertStatus(t, resp, http.StatusOK)

	run := lh.lastRun()

	// 2. Once open, the channel idles out 12 s after the open, as any other.
	lh.advance(LiveIdleAfter - time.Second)
	lh.handle.sweep()

	if run.wasKilled() {
		t.Fatal("a channel was idle-stopped less than 12 s after it opened")
	}

	lh.advance(time.Second)
	lh.handle.sweep()

	if !run.wasKilled() {
		t.Fatal("an open channel idle for 12 s still runs")
	}
}

func TestAVariantWaitingForItsFirstSegmentKeepsTheChannel(t *testing.T) {
	lh := newLiveHarness(t)
	_, hlsURL, run := lh.startChannel()
	lh.handle.wait = 5 * time.Second

	variant := make(chan *http.Response, 1)

	go func() {
		variant <- lh.do(http.MethodGet, strings.TrimSuffix(hlsURL, "master.m3u8")+"index.m3u8")
	}()

	eventually(t, "the variant wait", func() bool {
		lh.handle.mu.Lock()
		defer lh.handle.mu.Unlock()

		for _, state := range lh.handle.sessions {
			if state.current != nil && state.busy > 0 {
				return true
			}
		}

		return false
	})

	lh.advance(LiveIdleAfter + time.Second)
	lh.handle.sweep()

	if run.wasKilled() {
		t.Fatal("a channel was idle-stopped while a variant waited for its first segment")
	}

	run.writeSegment(t, 1)
	assertStatus(t, <-variant, http.StatusOK)

	lh.advance(LiveIdleAfter)
	lh.handle.sweep()

	if !run.wasKilled() {
		t.Fatal("a channel idle for 12 s after its last answer still runs")
	}
}

func TestAnIdleStopNamesItsOwnCode(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errIdle)

	if failure := openError(&channel{ctx: ctx}, context.Canceled); failure.code != "live_idle" ||
		failure.status != http.StatusConflict {
		t.Fatalf("idle stop = %d %s, want 409 live_idle", failure.status, failure.code)
	}
}

func TestDeleteLiveAndTheSessionEndStopTheChannel(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL, hlsURL, run := lh.startChannel()

	assertStatus(t, lh.do(http.MethodDelete, relayURL+"/live"), http.StatusNoContent)

	if !run.wasKilled() {
		t.Fatal("DELETE live left ffmpeg running")
	}

	if open, _ := lh.conns.counts(); open != 0 {
		t.Fatalf("%d upstream connections open after DELETE live", open)
	}

	assertError(t, lh.do(http.MethodGet, hlsURL), http.StatusNotFound, "not_found")
	assertStatus(t, lh.do(http.MethodDelete, relayURL+"/live"), http.StatusNoContent)

	again := lh.switchTo(relayURL, streamID)
	run = lh.lastRun()

	assertStatus(t, lh.do(http.MethodDelete, relayURL), http.StatusNoContent)

	if !run.wasKilled() {
		t.Fatal("ending the session left ffmpeg running")
	}

	if open, _ := lh.conns.counts(); open != 0 {
		t.Fatalf("%d upstream connections open after the session ended", open)
	}

	assertError(t, lh.do(http.MethodGet, again), http.StatusNotFound, "not_found")
}

func TestAnUpstreamErrorNamesTheStatusOnly(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL := lh.open(xtream())

	lh.respond = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "max connections for "+username, 509)
	}

	busy := lh.postLive(relayURL, map[string]string{"stream_id": streamID})
	assertStatus(t, busy, http.StatusServiceUnavailable)

	if body := readAll(t, busy); body != `{"error":"provider_busy"}`+"\n" {
		t.Fatalf("body = %q, want provider_busy alone", body)
	}

	lh.respond = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no such stream for "+username, http.StatusNotFound)
	}

	missing := lh.postLive(relayURL, map[string]string{"stream_id": streamID})
	assertStatus(t, missing, http.StatusBadGateway)

	if body := readAll(t, missing); body != `{"error":"upstream_status","status":404}`+"\n" {
		t.Fatalf("body = %q, want upstream_status and the code", body)
	}

	if len(lh.ffmpeg.started()) != 0 {
		t.Fatal("ffmpeg started for an upstream error")
	}

	if open, _ := lh.conns.counts(); open != 0 {
		t.Fatalf("%d upstream connections open after a refused channel", open)
	}

	lh.assertClean(relayURL)
}

func TestAnAnswerThatIsNotMPEGTSIsUnsupported(t *testing.T) {
	lh := newLiveHarness(t)
	relayURL := lh.open(xtream())

	lh.respond = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n")
	}

	assertError(t, lh.postLive(relayURL, map[string]string{"stream_id": streamID}), http.StatusUnprocessableEntity,
		"unsupported_format")

	lh.respond = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(bytes.Repeat([]byte("<html>"), 1000))
	}

	assertError(t, lh.postLive(relayURL, map[string]string{"stream_id": streamID}), http.StatusUnprocessableEntity,
		"unsupported_format")

	if len(lh.ffmpeg.started()) != 0 {
		t.Fatal("ffmpeg started for a non-TS answer")
	}
}

func TestANonH264ChannelIsTranscoded(t *testing.T) {
	lh := newLiveHarness(t)
	lh.codec = "mpeg2video"
	_, _, run := lh.startChannel()

	if !slices.Contains(run.args, "libx264") || slices.Contains(run.args, "copy") {
		t.Fatalf("args = %q, want an h264 encode", run.args)
	}

	head := run.readBytes(t, headBytes)
	if !bytes.Equal(head[:headBytes], lh.probed()[0]) {
		t.Fatal("the probed head was not replayed into ffmpeg")
	}
}

func TestFFmpegErrorTextNeverReachesTheLogger(t *testing.T) {
	lh := newLiveHarness(t)
	lh.ffmpeg.exitErr = fmt.Errorf("exit status 1: %s/live/%s/%s/%s.ts: Invalid data", panel, username, password,
		streamID)

	relayURL, _, run := lh.startChannel()

	// The channel ends on its own: upstream hangs up and ffmpeg fails.
	_ = run.stdin.Close()
	<-run.done

	eventually(t, "the failure line", func() bool {
		return strings.Contains(lh.logs.String(), "ffmpeg failed")
	})

	lh.assertClean(relayURL)
}

func TestParseProbeReadsTheFirstVideoStream(t *testing.T) {
	raw := `{"streams":[{"codec_type":"audio","codec_name":"ac3"},` +
		`{"codec_type":"video","codec_name":"mpeg2video","width":1920,"height":1080,` +
		`"avg_frame_rate":"0/0","r_frame_rate":"25/1"}]}`

	facts, err := parseProbe([]byte(raw))
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}

	if facts.VideoCodec != "mpeg2video" || facts.Height != 1080 || facts.Width != 1920 || facts.FrameRate != 25 {
		t.Fatalf("facts = %+v", facts)
	}

	if _, err := parseProbe([]byte(`{"streams":[{"codec_type":"audio","codec_name":"mp2"}]}`)); err == nil {
		t.Fatal("a head without video probed fine")
	}
}

// TestLiveThroughRealFFmpeg pipes a generated channel through the real
// ffprobe and ffmpeg and checks the first segment is h264 and aac.
func TestLiveThroughRealFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("runs ffmpeg")
	}

	for _, tool := range []string{
		"ffmpeg",
		"ffprobe",
	} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on PATH", tool)
		}
	}

	for name, video := range map[string][]string{
		"h264 is copied":      {"-c:v", "libx264", "-preset", "ultrafast", "-g", "25"},
		"mpeg2 is transcoded": {"-c:v", "mpeg2video", "-g", "25"},
	} {
		t.Run(name, func(t *testing.T) {
			channel := filepath.Join(t.TempDir(), "channel.ts")
			args := slices.Concat([]string{
				"-hide_banner", "-loglevel", "error", "-y",
				"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25",
				"-f", "lavfi", "-i", "sine=frequency=440",
				"-t", "10",
			}, video, []string{
				"-c:a", "mp2",
				"-f", "mpegts",
				channel,
			})

			if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("generate the channel: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(channel)
			if err != nil {
				t.Fatal(err)
			}

			lh := newLiveHarness(t)
			lh.handle.start = startLiveFFmpeg
			lh.handle.probe = probeHead
			lh.handle.headBytes = defaultHeadBytes
			lh.handle.wait = 30 * time.Second
			lh.respond = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(raw)
			}

			hlsURL := lh.switchTo(lh.open(xtream()), streamID)
			base := strings.TrimSuffix(hlsURL, "master.m3u8")

			assertStatus(t, lh.do(http.MethodGet, base+"index.m3u8"), http.StatusOK)

			segment := lh.do(http.MethodGet, base+"seg/0.ts")
			assertStatus(t, segment, http.StatusOK)

			file := filepath.Join(t.TempDir(), "0.ts")
			if err := os.WriteFile(file, []byte(readAll(t, segment)), 0o600); err != nil {
				t.Fatal(err)
			}

			out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0",
				file).Output()
			if err != nil {
				t.Fatalf("ffprobe the segment: %v", err)
			}

			if codecs := strings.Fields(string(out)); !slices.Equal(codecs, []string{"h264", "aac"}) {
				t.Fatalf("segment codecs = %q, want h264 and aac", codecs)
			}
		})
	}
}
