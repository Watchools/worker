package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// hlsPlaylistCap bounds a playlist body.
	hlsPlaylistCap = 1 << 20

	// hlsSegmentCap bounds a segment body, held whole in memory.
	hlsSegmentCap = 32 << 20

	// hlsRequestTimeout bounds each playlist or segment fetch; the policy
	// client sets no timeout of its own.
	hlsRequestTimeout = 30 * time.Second

	// hlsLiveEdge is how many segments from the end of the window a stream
	// starts, RFC 8216 6.3.3.
	hlsLiveEdge = 3

	// hlsMaxHeight is the tallest variant a stream picks while a shorter one
	// states its resolution.
	hlsMaxHeight = 1080
)

var (
	errHLSUnsupported   = errors.New("relay: hls feature unsupported")
	errHLSMalformed     = errors.New("relay: hls playlist malformed")
	errPlaylistTooLarge = errors.New("relay: hls playlist too large")
	errSegmentTooLarge  = errors.New("relay: hls segment too large")
	errHLSClosed        = errors.New("relay: hls stream closed")
)

// hlsStatusError is a non-2xx answer to a playlist or segment fetch.
type hlsStatusError struct {
	status int
}

func (e *hlsStatusError) Error() string {
	return "relay: hls upstream status " + strconv.Itoa(e.status)
}

// hlsFetchError is a fetch that failed in transport. It keeps the cause for
// errors.Is, the policy's refusals included, but never its text: a
// *url.Error names the URL, which carries the provider login.
type hlsFetchError struct {
	err error
}

func (e *hlsFetchError) Error() string {
	return "relay: hls fetch failed"
}

func (e *hlsFetchError) Unwrap() error {
	return e.err
}

// fetchFailed wraps a transport error, dropping the *url.Error around it.
func fetchFailed(err error) error {
	var wrapped *url.Error
	if errors.As(err, &wrapped) {
		err = wrapped.Err
	}

	return &hlsFetchError{err: err}
}

// malformed is errHLSMalformed naming the kind of defect, never the text.
func malformed(kind string) error {
	return fmt.Errorf("%w: %s", errHLSMalformed, kind)
}

// hlsSegment is one media segment with its media sequence number.
type hlsSegment struct {
	uri           *url.URL
	sequence      int64
	discontinuity bool
}

// hlsVariant is one #EXT-X-STREAM-INF entry of a master playlist; height
// is 0 when it states no resolution.
type hlsVariant struct {
	uri       *url.URL
	bandwidth int64
	height    int
}

// playlist is a parsed master or media playlist.
type playlist struct {
	master         bool
	variants       []hlsVariant
	targetDuration time.Duration
	segments       []hlsSegment
	ended          bool
}

// playlistParser holds what one pass over a playlist has read so far.
type playlistParser struct {
	base          *url.URL
	list          playlist
	media         bool
	hasTarget     bool
	sequence      int64
	segment       bool
	discontinuity bool
	variant       *hlsVariant
}

// parsePlaylist reads an RFC 8216 playlist whose URIs resolve against base,
// the final URL it was fetched from. Features the relay cannot hand to
// ffmpeg as plain MPEG-TS are errHLSUnsupported; unknown tags are ignored.
func parsePlaylist(body []byte, base *url.URL) (playlist, error) {
	text, ok := playlistText(body)
	if !ok {
		return playlist{}, malformed("no #EXTM3U header")
	}

	p := &playlistParser{base: base}

	for line := range strings.Lines(string(text)) {
		if err := p.line(strings.TrimSpace(line)); err != nil {
			return playlist{}, err
		}
	}

	return p.finish()
}

// playlistText is body from its #EXTM3U header on, past an optional UTF-8
// BOM and whitespace; ok is false when body opens with anything else.
func playlistText(body []byte) ([]byte, bool) {
	text := bytes.TrimLeft(bytes.TrimPrefix(body, []byte("\xEF\xBB\xBF")), " \t\r\n")

	return text, bytes.HasPrefix(text, []byte("#EXTM3U"))
}

func (p *playlistParser) line(line string) error {
	switch {
	case line == "":
		return nil
	case strings.HasPrefix(line, "#EXT"):
		return p.tag(line)
	case strings.HasPrefix(line, "#"):
		return nil
	default:
		return p.uri(line)
	}
}

func (p *playlistParser) tag(line string) error {
	name, value, _ := strings.Cut(line, ":")

	switch name {
	case "#EXT-X-STREAM-INF":
		attrs := parseAttributes(value)
		bandwidth, _ := strconv.ParseInt(attrs["BANDWIDTH"], 10, 64)

		p.list.master = true
		p.variant = &hlsVariant{
			bandwidth: bandwidth,
			height:    resolutionHeight(attrs["RESOLUTION"]),
		}
	case "#EXTINF":
		p.media = true
		p.segment = true
	case "#EXT-X-TARGETDURATION":
		// A 32-bit count of seconds keeps the Duration from overflowing.
		seconds, err := strconv.ParseInt(value, 10, 32)
		if err != nil || seconds <= 0 {
			return malformed("bad target duration")
		}

		p.hasTarget = true
		p.list.targetDuration = time.Duration(seconds) * time.Second
	case "#EXT-X-MEDIA-SEQUENCE":
		sequence, err := strconv.ParseInt(value, 10, 64)
		if err != nil || sequence < 0 {
			return malformed("bad media sequence")
		}

		p.sequence = sequence
	case "#EXT-X-DISCONTINUITY":
		p.discontinuity = true
	case "#EXT-X-ENDLIST":
		p.list.ended = true
	case "#EXT-X-MAP", "#EXT-X-BYTERANGE":
		return errHLSUnsupported
	case "#EXT-X-KEY":
		if parseAttributes(value)["METHOD"] != "NONE" {
			return errHLSUnsupported
		}
	}

	return nil
}

func (p *playlistParser) uri(line string) error {
	ref, err := url.Parse(line)
	if err != nil {
		return malformed("bad uri")
	}

	resolved := p.base.ResolveReference(ref)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return malformed("uri scheme is not http or https")
	}

	switch {
	case p.variant != nil:
		p.variant.uri = resolved
		p.list.variants = append(p.list.variants, *p.variant)
		p.variant = nil
	case p.segment:
		p.list.segments = append(p.list.segments, hlsSegment{
			uri:           resolved,
			discontinuity: p.discontinuity,
		})
		p.segment, p.discontinuity = false, false
	default:
		return malformed("uri without a tag")
	}

	return nil
}

// finish checks the playlist is one kind and numbers the segments, so a
// #EXT-X-MEDIA-SEQUENCE written late still counts.
func (p *playlistParser) finish() (playlist, error) {
	switch {
	case p.list.master && p.media:
		return playlist{}, malformed("master and media tags mixed")
	case p.list.master && len(p.list.variants) == 0:
		return playlist{}, malformed("master without variants")
	case p.list.master:
		return p.list, nil
	case !p.hasTarget:
		return playlist{}, malformed("no target duration")
	}

	for i := range p.list.segments {
		p.list.segments[i].sequence = p.sequence + int64(i)
	}

	return p.list, nil
}

// parseAttributes reads an RFC 8216 attribute list; a quoted value keeps
// its commas.
func parseAttributes(list string) map[string]string {
	attrs := map[string]string{}

	for list != "" {
		name, rest, ok := strings.Cut(list, "=")
		if !ok {
			break
		}

		var value string

		if quoted, isQuoted := strings.CutPrefix(rest, `"`); isQuoted {
			value, rest, _ = strings.Cut(quoted, `"`)
			_, rest, _ = strings.Cut(rest, ",")
		} else {
			value, rest, _ = strings.Cut(rest, ",")
		}

		attrs[strings.TrimSpace(name)] = strings.TrimSpace(value)
		list = rest
	}

	return attrs
}

// resolutionHeight is the height of a WIDTHxHEIGHT resolution, 0 when it
// states none.
func resolutionHeight(resolution string) int {
	_, raw, _ := strings.Cut(resolution, "x")

	height, err := strconv.Atoi(raw)
	if err != nil || height < 0 {
		return 0
	}

	return height
}

// chooseVariant picks the highest bandwidth among variants that state a
// height up to hlsMaxHeight, else the highest bandwidth overall.
func chooseVariant(variants []hlsVariant) hlsVariant {
	if best, ok := highestBandwidth(variants, func(v hlsVariant) bool {
		return v.height > 0 && v.height <= hlsMaxHeight
	}); ok {
		return best
	}

	best, _ := highestBandwidth(variants, func(hlsVariant) bool { return true })

	return best
}

// highestBandwidth is the first variant of the highest bandwidth that fits.
func highestBandwidth(variants []hlsVariant, fits func(hlsVariant) bool) (hlsVariant, bool) {
	var (
		best  hlsVariant
		found bool
	)

	for _, v := range variants {
		if fits(v) && (!found || v.bandwidth > best.bandwidth) {
			best, found = v, true
		}
	}

	return best, found
}

// reloadDelay is how long after the start of the previous load a media
// playlist is reloaded, RFC 8216 6.3.4: one target duration after a load
// that added segments, half of one (at least a second) after one that did not.
func reloadDelay(target time.Duration, grew bool) time.Duration {
	if grew {
		return target
	}

	return max(target/2, time.Second)
}

// hlsStream reads a live HLS channel of MPEG-TS segments as one byte stream:
// each segment fetched whole, handed out once, in media sequence order.
//
// Only the reading goroutine touches the playback state; Close only cancels
// ctx, so it is safe while a Read blocks and safe to repeat. Once ctx is done
// its cause is what every Read returns: io.EOF after an ended playlist,
// errHLSClosed after Close, or the error that ended the stream.
type hlsStream struct {
	ctx       context.Context
	cancel    context.CancelCauseFunc
	client    *http.Client
	userAgent string

	// now and after are the clock, replaced in tests.
	now   func() time.Time
	after func(time.Duration) <-chan time.Time

	// media is the media playlist's URL after redirects, reloaded and the
	// base of its segment URIs.
	media    *url.URL
	target   time.Duration
	ended    bool
	queue    []hlsSegment
	last     int64
	loadedAt time.Time
	grew     bool
	current  []byte
}

// newHLSStream starts a stream on first, an upstream answer whose body is a
// master or media playlist, and fetches the first segment before returning,
// so a stream that comes back has MPEG-TS bytes ready. ctx bounds every
// fetch and carries the LAN host the client may reach.
func newHLSStream(
	ctx context.Context,
	client *http.Client,
	userAgent string,
	first *http.Response,
) (*hlsStream, error) {
	s := buildHLSStream(ctx, client, userAgent)

	if err := s.start(first); err != nil {
		return nil, err
	}

	return s, nil
}

// buildHLSStream is a stream on the real clock that has fetched nothing yet.
func buildHLSStream(ctx context.Context, client *http.Client, userAgent string) *hlsStream {
	streamCtx, cancel := context.WithCancelCause(ctx)

	return &hlsStream{
		ctx:       streamCtx,
		cancel:    cancel,
		client:    client,
		userAgent: userAgent,
		now:       time.Now,
		after:     time.After,
		last:      -1,
	}
}

// start reads the first playlist, follows a master to its variant, and
// fetches the first segment; on error the stream is already ended.
func (s *hlsStream) start(first *http.Response) error {
	// 1. The caller's answer is the first load; its final URL is the base.
	s.loadedAt = s.now()

	body, err := readCapped(first.Body, first.ContentLength, hlsPlaylistCap, errPlaylistTooLarge)
	_ = first.Body.Close()

	if err != nil {
		return s.end(err)
	}

	list, err := parsePlaylist(body, first.Request.URL)
	if err != nil {
		return s.end(err)
	}

	// 2. A master names one variant, whose media playlist is loaded once
	// here and reloaded from then on; reload refuses a master inside it.
	if list.master {
		s.media = chooseVariant(list.variants).uri
		err = s.reload()
	} else {
		s.apply(list, first.Request.URL)
	}

	if err != nil {
		return s.end(err)
	}

	// 3. Fetch the first segment now, so a failure answers the open.
	data, err := s.next()
	if errors.Is(err, io.EOF) {
		err = malformed("no segments")
	}

	if err != nil {
		return s.end(err)
	}

	s.current = data

	return nil
}

// Read serves the current segment's bytes, fetching the next one once it is
// drained.
func (s *hlsStream) Read(p []byte) (int, error) {
	for {
		if s.ctx.Err() != nil {
			s.current = nil

			return 0, context.Cause(s.ctx)
		}

		if len(s.current) > 0 {
			break
		}

		data, err := s.next()
		if err != nil {
			return 0, s.end(err)
		}

		s.current = data
	}

	n := copy(p, s.current)
	s.current = s.current[n:]

	return n, nil
}

// Close ends the stream; a pending or later Read returns errHLSClosed.
func (s *hlsStream) Close() error {
	s.cancel(errHLSClosed)

	return nil
}

// end stops the stream with err, unless it already stopped, in which case
// the earlier cause wins: a fetch cut short by Close reports the close.
func (s *hlsStream) end(err error) error {
	if s.ctx.Err() != nil {
		return context.Cause(s.ctx)
	}

	s.cancel(err)

	return err
}

// next fetches the segment after the last one handed out, reloading the
// media playlist until one appears; io.EOF once an ended playlist is drained.
func (s *hlsStream) next() ([]byte, error) {
	for len(s.queue) == 0 {
		if s.ended {
			return nil, io.EOF
		}

		if err := s.wait(); err != nil {
			return nil, err
		}

		if err := s.reload(); err != nil {
			return nil, err
		}
	}

	segment := s.queue[0]
	s.queue = s.queue[1:]

	data, _, err := s.fetch(segment.uri, hlsSegmentCap, errSegmentTooLarge)
	if err != nil {
		return nil, err
	}

	s.last = segment.sequence

	return data, nil
}

// wait holds until the reload delay, measured from the start of the
// previous load, has passed.
func (s *hlsStream) wait() error {
	delay := reloadDelay(s.target, s.grew) - s.now().Sub(s.loadedAt)
	if delay <= 0 {
		return nil
	}

	select {
	case <-s.after(delay):
		return nil
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	}
}

// reload fetches the media playlist and queues what it adds.
func (s *hlsStream) reload() error {
	s.loadedAt = s.now()

	body, final, err := s.fetch(s.media, hlsPlaylistCap, errPlaylistTooLarge)
	if err != nil {
		return err
	}

	list, err := parsePlaylist(body, final)
	if err != nil {
		return err
	}

	if list.master {
		return malformed("master playlist where a media playlist was expected")
	}

	s.apply(list, final)

	return nil
}

// apply takes a media playlist loaded from from: the first one queues the
// live edge, every later one the segments after the last handed out, which
// is the window's start when the stream fell behind it (RFC 8216 6.3.5). A
// window that ends below the last segment handed out means the provider
// restarted its numbering, so the stream starts over at its live edge rather
// than wait for numbers it will not reach again.
func (s *hlsStream) apply(list playlist, from *url.URL) {
	window := list.segments
	restarted := len(window) > 0 && window[len(window)-1].sequence < s.last

	if s.last < 0 || restarted {
		window = window[max(0, len(window)-hlsLiveEdge):]
	} else if at := slices.IndexFunc(window, func(seg hlsSegment) bool { return seg.sequence > s.last }); at >= 0 {
		window = window[at:]
	} else {
		window = nil
	}

	s.media = from
	s.target = list.targetDuration
	s.ended = list.ended
	s.queue = window
	s.grew = len(window) > 0
}

// fetch GETs target whole, up to limit bytes, and returns the body with the
// URL it was answered from after redirects.
func (s *hlsStream) fetch(target *url.URL, limit int64, tooLarge error) ([]byte, *url.URL, error) {
	ctx, cancel := context.WithTimeout(s.ctx, hlsRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, nil, fetchFailed(err)
	}

	if s.userAgent != "" {
		req.Header.Set("User-Agent", s.userAgent)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, fetchFailed(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, nil, &hlsStatusError{status: resp.StatusCode}
	}

	body, err := readCapped(resp.Body, resp.ContentLength, limit, tooLarge)
	if err != nil {
		return nil, nil, err
	}

	return body, resp.Request.URL, nil
}

// readCapped reads body whole, or returns tooLarge once it passes limit; a
// body cut short is an error, never a partial result.
func readCapped(body io.Reader, length int64, limit int64, tooLarge error) ([]byte, error) {
	if length > limit {
		return nil, tooLarge
	}

	data, err := io.ReadAll(io.LimitReader(body, limit+1))

	switch {
	case err != nil:
		return nil, fetchFailed(err)
	case int64(len(data)) > limit:
		return nil, tooLarge
	}

	return data, nil
}
