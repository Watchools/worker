package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// tsSegmentBytes is a test segment's length: two MPEG-TS packets.
const tsSegmentBytes = 2 * 188

// tsSegment is two MPEG-TS packets whose payload bytes all carry seq, so
// the order read back names the segments.
func tsSegment(seq int) []byte {
	data := bytes.Repeat([]byte{byte(seq)}, tsSegmentBytes)
	data[0], data[188] = 0x47, 0x47

	return data
}

// segmentsIn names the test segments in data, in the order they were read.
func segmentsIn(t *testing.T, data []byte) []int {
	t.Helper()

	if len(data)%(tsSegmentBytes) != 0 {
		t.Fatalf("read %d bytes, not whole segments", len(data))
	}

	seqs := []int{}
	for at := 0; at < len(data); at += tsSegmentBytes {
		seqs = append(seqs, int(data[at+1]))
	}

	return seqs
}

// mediaPlaylist is a media playlist over the segments first..last.
func mediaPlaylist(target, first, last int, ended bool) string {
	var b strings.Builder

	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", target, first)

	for seq := first; seq <= last; seq++ {
		fmt.Fprintf(&b, "#EXTINF:%d.0,\nseg/%d.ts\n", target, seq)
	}

	if ended {
		b.WriteString("#EXT-X-ENDLIST\n")
	}

	return b.String()
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()

	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}

	return u
}

// fakeClock drives a stream's reload waits without real time: after records
// the wait and moves the clock past it at once, or never fires when stalled.
type fakeClock struct {
	mu      sync.Mutex
	at      time.Time
	waits   []time.Duration
	stalled bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{at: time.Unix(1_700_000_000, 0)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.at = c.at.Add(d)
}

func (c *fakeClock) after(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.waits = append(c.waits, d)
	if c.stalled {
		return nil
	}

	c.at = c.at.Add(d)
	fired := make(chan time.Time, 1)
	fired <- c.at

	return fired
}

func (c *fakeClock) recorded() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]time.Duration{}, c.waits...)
}

// hlsUpstream serves /live.m3u8 from a script of playlists, one per request
// and the last one from then on, an empty one answered 503, and /seg/<n>.ts as
// tsSegment(n).
type hlsUpstream struct {
	server *httptest.Server

	// segment, when set, answers a segment request instead of tsSegment.
	segment func(w http.ResponseWriter, r *http.Request, seq int)

	// onSegment, when set, runs on every segment request before the answer.
	onSegment func()

	mu        sync.Mutex
	playlists []string
	served    int
	segments  []int
}

func newHLSUpstream(t *testing.T, playlists ...string) *hlsUpstream {
	t.Helper()

	u := &hlsUpstream{playlists: playlists}
	u.server = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.server.Close)

	return u
}

func (u *hlsUpstream) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/live.m3u8":
		u.mu.Lock()
		body := u.playlists[min(u.served, len(u.playlists)-1)]
		u.served++
		u.mu.Unlock()

		if body == "" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)

			return
		}

		_, _ = io.WriteString(w, body)
	case strings.HasPrefix(r.URL.Path, "/seg/"):
		seq, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/seg/"), ".ts"))
		if err != nil {
			http.NotFound(w, r)

			return
		}

		u.mu.Lock()
		u.segments = append(u.segments, seq)
		u.mu.Unlock()

		if u.onSegment != nil {
			u.onSegment()
		}

		if u.segment != nil {
			u.segment(w, r, seq)

			return
		}

		_, _ = w.Write(tsSegment(seq))
	default:
		http.NotFound(w, r)
	}
}

func (u *hlsUpstream) url() string {
	return u.server.URL + "/live.m3u8"
}

func (u *hlsUpstream) segmentRequests() []int {
	u.mu.Lock()
	defer u.mu.Unlock()

	return append([]int{}, u.segments...)
}

// openTestStream fetches rawURL and starts a stream on the answer, its
// reload waits driven by clock.
func openTestStream(
	t *testing.T,
	ctx context.Context,
	client *http.Client,
	rawURL string,
	clock *fakeClock,
) (*hlsStream, error) {
	t.Helper()

	resp, err := get(t, client, rawURL)
	if err != nil {
		t.Fatalf("GET playlist: %v", err)
	}

	s := buildHLSStream(ctx, client, "")
	s.now, s.after = clock.now, clock.after

	if err := s.start(resp); err != nil {
		return nil, err
	}

	t.Cleanup(func() { _ = s.Close() })

	return s, nil
}

// openStream fetches rawURL and starts a stream through newHLSStream.
func openStream(t *testing.T, client *http.Client, userAgent string, rawURL string) (*hlsStream, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET playlist: %v", err)
	}

	s, err := newHLSStream(t.Context(), client, userAgent, resp)
	if err == nil {
		t.Cleanup(func() { _ = s.Close() })
	}

	return s, err
}

// readAsync reads once from s in a goroutine and hands back the error.
func readAsync(s *hlsStream) <-chan error {
	done := make(chan error, 1)

	go func() {
		_, err := s.Read(make([]byte, 64))
		done <- err
	}()

	return done
}

func awaitError(t *testing.T, done <-chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("Read still blocked")

		return nil
	}
}

func describeSegments(list playlist) []string {
	out := []string{}
	for _, seg := range list.segments {
		out = append(out, fmt.Sprintf("%d %s %t", seg.sequence, seg.uri, seg.discontinuity))
	}

	return out
}

func TestParsePlaylistReadsAMediaPlaylist(t *testing.T) {
	base := mustURL(t, "https://cdn.example.test/live/abc/index.m3u8?token=x")

	cases := []struct {
		name   string
		body   string
		target time.Duration
		ended  bool
		want   []string
	}{
		{
			name: "full",
			body: "\xEF\xBB\xBF \r\n#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:41\n" +
				"#EXT-X-KEY:METHOD=NONE\n#EXT-X-PROGRAM-DATE-TIME:2026-12-03T10:00:00Z\n" +
				"#EXTINF:6.0,\nseg41.ts\n" +
				"#EXT-X-DISCONTINUITY\n#EXTINF:6.0,title\r\n../other/seg42.ts?x=1\r\n" +
				"# a comment\n#EXTINF:6,\nhttp://abs.example.test/seg43.ts\n#EXT-X-ENDLIST\n",
			target: 6 * time.Second,
			ended:  true,
			want: []string{
				"41 https://cdn.example.test/live/abc/seg41.ts false",
				"42 https://cdn.example.test/live/other/seg42.ts?x=1 true",
				"43 http://abs.example.test/seg43.ts false",
			},
		},
		{
			name:   "media sequence defaults to zero",
			body:   "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/a.ts\n#EXTINF:2,\n//other.example.test/b.ts\n",
			target: 2 * time.Second,
			want: []string{
				"0 https://cdn.example.test/a.ts false",
				"1 https://other.example.test/b.ts false",
			},
		},
		{
			name:   "an empty live window",
			body:   "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:9\n",
			target: 4 * time.Second,
			want:   []string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list, err := parsePlaylist([]byte(tc.body), base)
			if err != nil {
				t.Fatalf("parsePlaylist: %v", err)
			}

			if list.master {
				t.Fatal("parsed as a master playlist")
			}

			if list.targetDuration != tc.target || list.ended != tc.ended {
				t.Fatalf("target, ended = %v, %t, want %v, %t", list.targetDuration, list.ended, tc.target, tc.ended)
			}

			if got := describeSegments(list); !slices.Equal(got, tc.want) {
				t.Fatalf("segments = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParsePlaylistReadsAMasterPlaylist(t *testing.T) {
	base := mustURL(t, "http://panel.example.test/hls/master.m3u8")
	body := "#EXTM3U\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\",URI=\"audio.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=800000,CODECS=\"avc1.4d401e,mp4a.40.2\",RESOLUTION=640x360\n" +
		"low/index.m3u8\n" +
		"#EXT-X-STREAM-INF:RESOLUTION=1920x1080,BANDWIDTH=5000000\n" +
		"https://cdn.example.test/hi.m3u8\n" +
		"#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=100000,URI=\"iframe.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=9000000\n" +
		"uhd.m3u8\n"

	list, err := parsePlaylist([]byte(body), base)
	if err != nil {
		t.Fatalf("parsePlaylist: %v", err)
	}

	if !list.master {
		t.Fatal("parsed as a media playlist")
	}

	got := []string{}
	for _, v := range list.variants {
		got = append(got, fmt.Sprintf("%d %d %s", v.bandwidth, v.height, v.uri))
	}

	want := []string{
		"800000 360 http://panel.example.test/hls/low/index.m3u8",
		"5000000 1080 https://cdn.example.test/hi.m3u8",
		"9000000 0 http://panel.example.test/hls/uhd.m3u8",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("variants = %q, want %q", got, want)
	}
}

func TestChooseVariantPrefersTheBestFitUpTo1080Lines(t *testing.T) {
	variant := func(bandwidth int64, height int) hlsVariant {
		return hlsVariant{bandwidth: bandwidth, height: height}
	}

	cases := []struct {
		name     string
		variants []hlsVariant
		want     hlsVariant
	}{
		{
			name: "highest bandwidth at or under 1080",
			variants: []hlsVariant{
				variant(800_000, 360),
				variant(15_000_000, 2160),
				variant(5_000_000, 1080),
				variant(2_500_000, 720),
			},
			want: variant(5_000_000, 1080),
		},
		{
			name: "no resolution stated",
			variants: []hlsVariant{
				variant(800_000, 0),
				variant(9_000_000, 0),
				variant(2_500_000, 0),
			},
			want: variant(9_000_000, 0),
		},
		{
			name: "none fits",
			variants: []hlsVariant{
				variant(12_000_000, 1440),
				variant(20_000_000, 2160),
			},
			want: variant(20_000_000, 2160),
		},
		{
			name: "a fitting variant beats an unstated one",
			variants: []hlsVariant{
				variant(9_000_000, 0),
				variant(2_500_000, 720),
			},
			want: variant(2_500_000, 720),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := chooseVariant(tc.variants); got != tc.want {
				t.Fatalf("chooseVariant = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParsePlaylistRefusesUnsupportedFeatures(t *testing.T) {
	base := mustURL(t, "http://panel.example.test/live.m3u8")
	head := "#EXTM3U\n#EXT-X-TARGETDURATION:4\n"

	cases := []struct {
		name string
		tag  string
		want error
	}{
		{name: "init section", tag: "#EXT-X-MAP:URI=\"init.mp4\"", want: errHLSUnsupported},
		{name: "aes-128", tag: "#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"", want: errHLSUnsupported},
		{name: "sample-aes", tag: "#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"key.bin\"", want: errHLSUnsupported},
		{name: "byte range", tag: "#EXT-X-BYTERANGE:1000@0", want: errHLSUnsupported},
		{name: "no encryption", tag: "#EXT-X-KEY:METHOD=NONE", want: nil},
		{name: "unknown tag", tag: "#EXT-X-SOMETHING-NEW:A=1", want: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parsePlaylist([]byte(head+tc.tag+"\n#EXTINF:4,\nseg/0.ts\n"), base)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("parsePlaylist = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestParsePlaylistRefusesMalformedPlaylists(t *testing.T) {
	base := mustURL(t, "http://panel.example.test/live/secret/live.m3u8")

	cases := []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "no header", body: "#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n"},
		{name: "a document", body: "<html>secret</html>"},
		{name: "ftp segment", body: "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nftp://u:secret@host/secret.ts\n"},
		{name: "file segment", body: "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nfile:///etc/secret\n"},
		{name: "data variant", body: "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\ndata:,secret\n"},
		{name: "no target duration", body: "#EXTM3U\n#EXTINF:4,\nseg.ts\n"},
		{name: "a target duration over a minute", body: "#EXTM3U\n#EXT-X-TARGETDURATION:61\n#EXTINF:4,\nseg.ts\n"},
		{
			name: "a media sequence that overflows",
			body: "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:9223372036854775807\n" +
				"#EXTINF:4,\nseg.ts\n#EXTINF:4,\nseg2.ts\n",
		},
		{name: "a master without variants", body: "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n"},
		{name: "master and media mixed", body: "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv.m3u8\n#EXTINF:4,\nseg.ts\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parsePlaylist([]byte(tc.body), base)
			if !errors.Is(err, errHLSMalformed) {
				t.Fatalf("parsePlaylist = %v, want %v", err, errHLSMalformed)
			}

			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error %q carries the playlist text", err)
			}
		})
	}
}

func TestReloadDelayIsATargetDurationAfterGrowthAndHalfOtherwise(t *testing.T) {
	cases := []struct {
		target time.Duration
		grew   bool
		want   time.Duration
	}{
		{target: 4 * time.Second, grew: true, want: 4 * time.Second},
		{target: 4 * time.Second, grew: false, want: 2 * time.Second},
		{target: time.Second, grew: false, want: time.Second},
		{target: time.Second, grew: true, want: time.Second},
	}

	for _, tc := range cases {
		if got := reloadDelay(tc.target, tc.grew); got != tc.want {
			t.Fatalf("reloadDelay(%v, %t) = %v, want %v", tc.target, tc.grew, got, tc.want)
		}
	}
}

func TestAStreamStartsThreeSegmentsFromTheLiveEdge(t *testing.T) {
	u := newHLSUpstream(t, mediaPlaylist(4, 10, 15, false))

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), newFakeClock())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	if got := u.segmentRequests(); !slices.Equal(got, []int{13}) {
		t.Fatalf("segments fetched before the first Read = %v, want [13]", got)
	}

	head := make([]byte, tsSegmentBytes)
	if _, err := io.ReadFull(s, head); err != nil {
		t.Fatalf("Read: %v", err)
	}

	if !tsSynced(head) {
		t.Fatal("the first bytes are not MPEG-TS")
	}

	if got := segmentsIn(t, head); !slices.Equal(got, []int{13}) {
		t.Fatalf("first segment = %v, want [13]", got)
	}
}

func TestAStreamServesEverySegmentOnceInOrderAcrossReloads(t *testing.T) {
	u := newHLSUpstream(t,
		mediaPlaylist(4, 0, 2, false),
		mediaPlaylist(4, 0, 3, false),
		mediaPlaylist(4, 0, 3, false),
		mediaPlaylist(4, 2, 5, true),
	)

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), newFakeClock())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := io.ReadAll(s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	want := []int{0, 1, 2, 3, 4, 5}
	if got := segmentsIn(t, data); !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}

	if got := u.segmentRequests(); !slices.Equal(got, want) {
		t.Fatalf("segments fetched = %v, want %v", got, want)
	}

	if n, err := s.Read(make([]byte, 8)); n != 0 || err != io.EOF {
		t.Fatalf("Read after the end = %d, %v, want 0, EOF", n, err)
	}
}

func TestAStreamThatFellBehindContinuesFromTheWindowStart(t *testing.T) {
	u := newHLSUpstream(t,
		mediaPlaylist(4, 0, 2, false),
		mediaPlaylist(4, 10, 12, true),
	)

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), newFakeClock())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := io.ReadAll(s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	if got, want := segmentsIn(t, data), []int{0, 1, 2, 10, 11, 12}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}
}

func TestAStreamWhoseNumberingRestartsContinuesFromTheNewLiveEdge(t *testing.T) {
	u := newHLSUpstream(t,
		mediaPlaylist(4, 100, 102, false),
		mediaPlaylist(4, 0, 5, false),
		mediaPlaylist(4, 0, 5, true),
	)

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), newFakeClock())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := io.ReadAll(s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	if got, want := segmentsIn(t, data), []int{100, 101, 102, 3, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}
}

func TestAnEndedPlaylistDrainsThenEndsWithEOF(t *testing.T) {
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 5, true))

	s, err := openStream(t, u.server.Client(), "", u.url())
	if err != nil {
		t.Fatalf("newHLSStream: %v", err)
	}

	data, err := io.ReadAll(s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	if got, want := segmentsIn(t, data), []int{0, 1, 2, 3, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}

	if _, err := s.Read(make([]byte, 8)); err != io.EOF {
		t.Fatalf("Read after the end = %v, want EOF", err)
	}
}

func TestReloadsWaitFromTheStartOfThePreviousLoad(t *testing.T) {
	clock := newFakeClock()
	u := newHLSUpstream(t,
		mediaPlaylist(4, 0, 2, false),
		mediaPlaylist(4, 0, 2, false),
		mediaPlaylist(4, 0, 3, false),
		mediaPlaylist(4, 0, 3, true),
	)
	u.onSegment = func() { clock.advance(250 * time.Millisecond) }

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), clock)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	if _, err := io.ReadAll(s); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	// Three segments took 750 ms of the first wait; the unchanged reload
	// halves the next; the reload that added one segment spent 250 ms on it.
	want := []time.Duration{
		3250 * time.Millisecond,
		2 * time.Second,
		3750 * time.Millisecond,
	}
	if got := clock.recorded(); !slices.Equal(got, want) {
		t.Fatalf("waits = %v, want %v", got, want)
	}
}

func TestASegmentErrorEndsTheStreamWithItsStatus(t *testing.T) {
	// A 404 or 410 is an expired segment and skipped; any other 4xx ends.
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 2, false))
	u.segment = failSegment(1, http.StatusForbidden, 100)

	s, err := openStream(t, u.server.Client(), "", u.url())
	if err != nil {
		t.Fatalf("newHLSStream: %v", err)
	}

	if _, err := io.ReadFull(s, make([]byte, tsSegmentBytes)); err != nil {
		t.Fatalf("Read: %v", err)
	}

	_, err = s.Read(make([]byte, 8))

	var status *hlsStatusError
	if !errors.As(err, &status) || status.status != http.StatusForbidden {
		t.Fatalf("Read = %v, want a 403 status error", err)
	}

	if text := err.Error(); strings.Contains(text, "seg") || strings.Contains(text, "127.0.0.1") {
		t.Fatalf("error %q names the upstream", text)
	}

	if _, again := s.Read(make([]byte, 8)); !errors.As(again, &status) {
		t.Fatalf("Read after the end = %v, want the status error again", again)
	}
}

func TestABusyProviderFailsTheStartWithItsStatus(t *testing.T) {
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 2, false))
	u.segment = func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(providerBusy)
	}

	_, err := openStream(t, u.server.Client(), "", u.url())

	var status *hlsStatusError
	if !errors.As(err, &status) || status.status != providerBusy {
		t.Fatalf("newHLSStream = %v, want a %d status error", err, providerBusy)
	}
}

func TestASegmentOverTheCapFailsTheStream(t *testing.T) {
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 0, false))
	u.segment = func(w http.ResponseWriter, _ *http.Request, _ int) {
		chunk := make([]byte, 1<<20)
		for range hlsSegmentCap / len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}

		_, _ = w.Write([]byte{0x47})
	}

	_, err := openStream(t, u.server.Client(), "", u.url())
	if !errors.Is(err, errSegmentTooLarge) {
		t.Fatalf("newHLSStream = %v, want %v", err, errSegmentTooLarge)
	}
}

func TestAPlaylistOverTheCapFailsTheStart(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://panel.example.test/live.m3u8", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	body := "#EXTM3U\n" + strings.Repeat("# padding\n", hlsPlaylistCap/10+1)
	first := &http.Response{
		StatusCode:    http.StatusOK,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: -1,
		Request:       req,
	}

	if _, err := newHLSStream(t.Context(), http.DefaultClient, "", first); !errors.Is(err, errPlaylistTooLarge) {
		t.Fatalf("newHLSStream = %v, want %v", err, errPlaylistTooLarge)
	}
}

func TestAnUnsupportedPlaylistFailsTheStartOrEndsTheStream(t *testing.T) {
	refused := "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\nseg/0.ts\n"

	t.Run("at the start", func(t *testing.T) {
		u := newHLSUpstream(t, refused)

		if _, err := openStream(t, u.server.Client(), "", u.url()); !errors.Is(err, errHLSUnsupported) {
			t.Fatalf("newHLSStream = %v, want %v", err, errHLSUnsupported)
		}
	})

	t.Run("on a reload", func(t *testing.T) {
		u := newHLSUpstream(t, mediaPlaylist(4, 0, 0, false), refused)

		s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), newFakeClock())
		if err != nil {
			t.Fatalf("start: %v", err)
		}

		_, err = io.ReadAll(s)
		if !errors.Is(err, errHLSUnsupported) {
			t.Fatalf("ReadAll = %v, want %v", err, errHLSUnsupported)
		}
	})
}

func TestAStreamFollowsTheRedirectedMasterAndSendsOnlyTheUserAgent(t *testing.T) {
	type seen struct {
		path   string
		header http.Header
	}

	var (
		mu       sync.Mutex
		requests []seen
		port     string
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, seen{path: r.URL.Path, header: r.Header.Clone()})
		mu.Unlock()

		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/hls/master.m3u8", http.StatusFound)
		case "/hls/master.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=15000000,RESOLUTION=3840x2160\nv/2160.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080\nv/1080.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720\nv/720.m3u8\n")
		case "/hls/v/1080.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:7\n"+
				"#EXTINF:4,\ns7.ts\n"+
				"#EXTINF:4,\nhttp://provider.example.test:"+port+"/abs/s8.ts\n"+
				"#EXT-X-ENDLIST\n")
		case "/hls/v/s7.ts":
			_, _ = w.Write(tsSegment(7))
		case "/abs/s8.ts":
			_, _ = w.Write(tsSegment(8))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	_, port, _ = strings.Cut(upstream.Listener.Addr().String(), ":")
	fake := newFakeNet(t, upstream, map[string]string{
		"provider.example.test": publicIP,
	})
	client := fake.policy(false).Client()

	s, err := openStream(t, client, "TestAgent/1", "http://provider.example.test:"+port+"/start")
	if err != nil {
		t.Fatalf("newHLSStream: %v", err)
	}

	data, err := io.ReadAll(s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	if got, want := segmentsIn(t, data), []int{7, 8}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}

	mu.Lock()
	defer mu.Unlock()

	paths := []string{}
	for _, r := range requests {
		paths = append(paths, r.path)

		if got := r.header.Get("User-Agent"); got != "TestAgent/1" {
			t.Fatalf("%s User-Agent = %q, want TestAgent/1", r.path, got)
		}

		for name := range r.header {
			if name != "User-Agent" && name != "Accept-Encoding" {
				t.Fatalf("%s carries header %s", r.path, name)
			}
		}
	}

	want := []string{"/start", "/hls/master.m3u8", "/hls/v/1080.m3u8", "/hls/v/s7.ts", "/abs/s8.ts"}
	if !slices.Equal(paths, want) {
		t.Fatalf("requests = %v, want %v", paths, want)
	}
}

func TestCloseUnblocksAReadWaitingOnASegment(t *testing.T) {
	entered := make(chan struct{}, 1)

	u := newHLSUpstream(t, mediaPlaylist(4, 0, 2, false))
	u.segment = func(w http.ResponseWriter, r *http.Request, seq int) {
		if seq == 1 {
			entered <- struct{}{}
			<-r.Context().Done()

			return
		}

		_, _ = w.Write(tsSegment(seq))
	}

	s, err := openStream(t, u.server.Client(), "", u.url())
	if err != nil {
		t.Fatalf("newHLSStream: %v", err)
	}

	if _, err := io.ReadFull(s, make([]byte, tsSegmentBytes)); err != nil {
		t.Fatalf("Read: %v", err)
	}

	done := readAsync(s)

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the next segment was never requested")
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := awaitError(t, done); !errors.Is(err, errHLSClosed) {
		t.Fatalf("blocked Read = %v, want %v", err, errHLSClosed)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if _, err := s.Read(make([]byte, 8)); !errors.Is(err, errHLSClosed) {
		t.Fatalf("Read after Close = %v, want %v", err, errHLSClosed)
	}
}

func TestCancellingTheContextEndsAStreamWaitingToReload(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	clock := newFakeClock()
	clock.stalled = true

	u := newHLSUpstream(t, mediaPlaylist(4, 0, 0, false))

	s, err := openTestStream(t, ctx, u.server.Client(), u.url(), clock)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	if _, err := io.ReadFull(s, make([]byte, tsSegmentBytes)); err != nil {
		t.Fatalf("Read: %v", err)
	}

	done := readAsync(s)

	eventually(t, "the reload wait", func() bool { return len(clock.recorded()) == 1 })
	cancel()

	if err := awaitError(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked Read = %v, want %v", err, context.Canceled)
	}
}

// readAllBounded reads r to its end, closing s and failing the test when that
// takes over two seconds, as a stream that never ends would.
func readAllBounded(t *testing.T, r io.Reader, s *hlsStream) ([]byte, error) {
	t.Helper()

	type result struct {
		data []byte
		err  error
	}

	done := make(chan result, 1)

	go func() {
		data, err := io.ReadAll(r)
		done <- result{data: data, err: err}
	}()

	select {
	case got := <-done:
		return got.data, got.err
	case <-time.After(2 * time.Second):
		_ = s.Close()
		t.Fatal("the stream never ended")

		return nil, nil
	}
}

// failSegment answers segment seq with status for its first times requests,
// and every other segment as tsSegment.
func failSegment(seq int, status int, times int) func(w http.ResponseWriter, r *http.Request, n int) {
	var (
		mu     sync.Mutex
		failed int
	)

	return func(w http.ResponseWriter, _ *http.Request, n int) {
		mu.Lock()
		fail := n == seq && failed < times
		if fail {
			failed++
		}
		mu.Unlock()

		if fail {
			http.Error(w, "refused", status)

			return
		}

		_, _ = w.Write(tsSegment(n))
	}
}

func TestATransientSegmentFailureIsRetriedWithBackoff(t *testing.T) {
	clock := newFakeClock()
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 2, false), mediaPlaylist(4, 0, 2, true))
	u.segment = failSegment(1, http.StatusServiceUnavailable, 2)

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), clock)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := readAllBounded(t, s, s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	if got, want := segmentsIn(t, data), []int{0, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}

	if got, want := u.segmentRequests(), []int{0, 1, 1, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("segments fetched = %v, want %v", got, want)
	}

	if got := clock.recorded(); len(got) < 2 || got[0] != time.Second || got[1] != 2*time.Second {
		t.Fatalf("waits = %v, want 1s then 2s first", got)
	}
}

func TestATransientReloadFailureIsRetried(t *testing.T) {
	clock := newFakeClock()
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 0, false), "", mediaPlaylist(4, 0, 1, true))

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), clock)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := readAllBounded(t, s, s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	if got, want := segmentsIn(t, data), []int{0, 1}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}

	if got, want := clock.recorded(), []time.Duration{4 * time.Second, time.Second}; !slices.Equal(got, want) {
		t.Fatalf("waits = %v, want %v", got, want)
	}
}

func TestRetriesEndTheStreamOnceExhausted(t *testing.T) {
	clock := newFakeClock()
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 2, false))
	u.segment = failSegment(1, http.StatusBadGateway, 100)

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), clock)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	_, err = readAllBounded(t, s, s)

	var status *hlsStatusError
	if !errors.As(err, &status) || status.status != http.StatusBadGateway {
		t.Fatalf("ReadAll = %v, want a 502 status error", err)
	}

	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	if got := clock.recorded(); !slices.Equal(got, want) {
		t.Fatalf("waits = %v, want %v", got, want)
	}
}

func TestAnExpiredSegmentIsSkipped(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			u := newHLSUpstream(t, mediaPlaylist(4, 0, 2, false), mediaPlaylist(4, 0, 3, true))
			u.segment = failSegment(1, code, 100)

			s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), newFakeClock())
			if err != nil {
				t.Fatalf("start: %v", err)
			}

			data, err := readAllBounded(t, s, s)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}

			if got, want := segmentsIn(t, data), []int{0, 2, 3}; !slices.Equal(got, want) {
				t.Fatalf("segments read = %v, want %v", got, want)
			}

			if got, want := u.segmentRequests(), []int{0, 1, 2, 3}; !slices.Equal(got, want) {
				t.Fatalf("segments fetched = %v, want %v", got, want)
			}
		})
	}
}

func TestAPolicyRefusalEndsTheStreamAtOnce(t *testing.T) {
	clock := newFakeClock()
	u := newHLSUpstream(t, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n"+
		"#EXTINF:4,\nseg/0.ts\n"+
		"#EXTINF:4,\nhttp://private.example.test/seg/1.ts\n")

	client := newFakeNet(t, u.server, map[string]string{
		"provider.example.test": publicIP,
		"private.example.test":  "10.0.0.7",
	}).policy(false).Client()

	s, err := openTestStream(t, t.Context(), client, "http://provider.example.test/live.m3u8", clock)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	if _, err := readAllBounded(t, s, s); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("ReadAll = %v, want %v", err, ErrBlockedAddress)
	}

	if got := clock.recorded(); len(got) != 0 {
		t.Fatalf("waits = %v, want none for a refusal", got)
	}
}

func TestAStaleReloadQueuesNothing(t *testing.T) {
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 5, false), mediaPlaylist(4, 0, 4, true))

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), newFakeClock())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := readAllBounded(t, s, s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	if got, want := segmentsIn(t, data), []int{3, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}

	if got, want := u.segmentRequests(), []int{3, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("segments fetched = %v, want %v", got, want)
	}
}

func TestAReloadQueuesTheNewest32Segments(t *testing.T) {
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 2, false), mediaPlaylist(4, 0, 100, true))

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), newFakeClock())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := readAllBounded(t, s, s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	want := []int{0, 1, 2}
	for seq := 69; seq <= 100; seq++ {
		want = append(want, seq)
	}

	if got := segmentsIn(t, data); !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}
}

// slidingPlaylist is a window of three segments from seg/<first>.ts that
// states no media sequence, so every reload numbers them 0 to 2.
func slidingPlaylist(first int) string {
	var b strings.Builder

	b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:4\n")

	for seq := first; seq < first+3; seq++ {
		fmt.Fprintf(&b, "#EXTINF:4,\nseg/%d.ts\n", seq)
	}

	return b.String()
}

func TestAPlaylistThatStopsGrowingEndsTheStream(t *testing.T) {
	clock := newFakeClock()
	began := clock.now()
	u := newHLSUpstream(t, slidingPlaylist(10), slidingPlaylist(11), slidingPlaylist(12))

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), clock)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := readAllBounded(t, s, s)
	if !errors.Is(err, errHLSStalled) {
		t.Fatalf("ReadAll = %v, want %v", err, errHLSStalled)
	}

	if got, want := segmentsIn(t, data), []int{10, 11, 12}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}

	if elapsed := clock.now().Sub(began); elapsed < time.Minute || elapsed > 62*time.Second {
		t.Fatalf("ended after %v, want a minute without growth", elapsed)
	}
}

func TestTheFetchedReaderNeverWaitsForAReload(t *testing.T) {
	clock := newFakeClock()
	clock.stalled = true
	u := newHLSUpstream(t, mediaPlaylist(4, 0, 5, false))

	s, err := openTestStream(t, t.Context(), u.server.Client(), u.url(), clock)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	data, err := readAllBounded(t, s.fetched(), s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	if got, want := segmentsIn(t, data), []int{3, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("segments read = %v, want %v", got, want)
	}

	if got := clock.recorded(); len(got) != 0 {
		t.Fatalf("waits = %v, want none", got)
	}
}
