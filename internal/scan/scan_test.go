package scan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"
)

type fakeProber struct {
	facts *Facts
	err   error
	paths []string
}

func (f *fakeProber) Probe(_ context.Context, path string) (*Facts, error) {
	f.paths = append(f.paths, path)

	return f.facts, f.err
}

func writeFile(t *testing.T, path string, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func hashOf(raw string) string {
	sum := sha256.Sum256([]byte(raw))

	return hex.EncodeToString(sum[:])
}

func rawRels(items []Item) []string {
	rels := make([]string, 0, len(items))
	for _, item := range items {
		rels = append(rels, item.RawRel)
	}

	return rels
}

func TestScanIndexesVideosAndSkipsEverythingElse(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	writeFile(t, filepath.Join(root, "Movies", "Heat.1995.mkv"), "heat")
	writeFile(t, filepath.Join(root, "Movies", "Heat.1995.srt"), "subtitles")
	writeFile(t, filepath.Join(root, "notes.txt"), "notes")
	writeFile(t, filepath.Join(root, ".hidden.mkv"), "hidden")
	writeFile(t, filepath.Join(root, ".cache", "inside.mkv"), "hidden dir")
	writeFile(t, filepath.Join(outside, "elsewhere.mp4"), "elsewhere")

	if err := os.Symlink(filepath.Join(outside, "elsewhere.mp4"), filepath.Join(root, "link.mp4")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if err := os.Symlink(outside, filepath.Join(root, "linked-dir")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	items, err := Scan(context.Background(), "4", root, nil, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	want := []string{"Movies/Heat.1995.mkv"}
	if got := rawRels(items); !reflect.DeepEqual(got, want) {
		t.Fatalf("indexed %v, want %v", got, want)
	}
}

func TestScanFillsSizeMTimeAndHash(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Movies", "Heat.1995.mkv")
	writeFile(t, path, "twelve bytes")

	mtime := time.Unix(1790000000, 0)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	items, err := Scan(context.Background(), "4", root, nil, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if len(items) != 1 {
		t.Fatalf("expected one item, got %d", len(items))
	}

	item := items[0]
	if item.Size != 12 || item.MTime != 1790000000 {
		t.Fatalf("size/mtime = %d/%d", item.Size, item.MTime)
	}

	if item.PathHash != hashOf("Movies/Heat.1995.mkv") || item.RelPath != "Movies/Heat.1995.mkv" {
		t.Fatalf("hash/rel wrong: %+v", item)
	}

	if item.Facts != nil {
		t.Fatalf("a nil prober must leave Facts nil, got %+v", item.Facts)
	}
}

func TestScanNFDNameGivesNFCRelPathAndRawBytesHash(t *testing.T) {
	root := t.TempDir()
	nfd := norm.NFD.String("Amélie (2001).mkv")
	nfc := norm.NFC.String(nfd)

	if nfd == nfc {
		t.Fatal("fixture must differ between NFD and NFC")
	}

	writeFile(t, filepath.Join(root, nfd), "amelie")

	items, err := Scan(context.Background(), "4", root, nil, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if len(items) != 1 {
		t.Fatalf("expected one item, got %d", len(items))
	}

	item := items[0]
	if item.RawRel != nfd {
		t.Skipf("filesystem normalised the name to %q", item.RawRel)
	}

	if item.RelPath != nfc {
		t.Fatalf("RelPath = %q, want NFC %q", item.RelPath, nfc)
	}

	if item.PathHash != hashOf(nfd) {
		t.Fatalf("PathHash must hash the raw NFD bytes")
	}

	if item.PathHash == hashOf(nfc) {
		t.Fatal("PathHash must not hash the NFC display form")
	}
}

func TestDisplayPathReplacesInvalidUTF8(t *testing.T) {
	got := displayPath("Movies/bad\xffname.mkv")
	want := "Movies/bad�name.mkv"

	if got != want {
		t.Fatalf("displayPath = %q, want %q", got, want)
	}
}

func TestUnchangedRescanKeepsPathHashes(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a", "one.mkv"), "1")
	writeFile(t, filepath.Join(root, "two.mp4"), "2")

	first, err := Scan(context.Background(), "4", root, nil, nil)
	if err != nil {
		t.Fatalf("first Scan: %v", err)
	}

	second, err := Scan(context.Background(), "4", root, nil, nil)
	if err != nil {
		t.Fatalf("second Scan: %v", err)
	}

	if !reflect.DeepEqual(first, second) {
		t.Fatalf("rescan differs:\n%+v\n%+v", first, second)
	}
}

func TestScanAttachesFactsAndToleratesProbeFailure(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "one.mkv"), "1")

	facts := &Facts{Duration: 10.5, Container: "matroska", VideoCodec: "hevc", Width: 1920, Height: 800}
	prober := &fakeProber{facts: facts}

	items, err := Scan(context.Background(), "4", root, prober, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if !reflect.DeepEqual(items[0].Facts, facts) {
		t.Fatalf("Facts = %+v, want %+v", items[0].Facts, facts)
	}

	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	if want := []string{filepath.Join(resolved, "one.mkv")}; !reflect.DeepEqual(prober.paths, want) {
		t.Fatalf("prober saw %v, want %v", prober.paths, want)
	}

	broken := &fakeProber{err: errors.New("ffprobe exploded")}

	items, err = Scan(context.Background(), "4", root, broken, nil)
	if err != nil {
		t.Fatalf("a probe failure must not fail the scan: %v", err)
	}

	if items[0].Facts != nil {
		t.Fatalf("expected nil Facts after a probe failure, got %+v", items[0].Facts)
	}
}

func TestScanStopsOnCancelledContext(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "one.mkv"), "1")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := Scan(ctx, "4", root, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestScanFollowsASymlinkedRoot(t *testing.T) {
	real := t.TempDir()
	writeFile(t, filepath.Join(real, "one.mkv"), "1")

	link := filepath.Join(t.TempDir(), "library")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	items, err := Scan(context.Background(), "4", link, nil, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if got := rawRels(items); !reflect.DeepEqual(got, []string{"one.mkv"}) {
		t.Fatalf("indexed %v", got)
	}
}

func TestScanMissingRootIsAnError(t *testing.T) {
	if _, err := Scan(context.Background(), "4", filepath.Join(t.TempDir(), "gone"), nil, nil); err == nil {
		t.Fatal("expected an error for a missing root")
	}
}

func TestMissingFFProbeGivesNilFacts(t *testing.T) {
	t.Setenv("PATH", "")

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "one.mkv"), "1")

	prober := NewFFProbe()

	facts, err := prober.Probe(context.Background(), filepath.Join(root, "one.mkv"))
	if err != nil || facts != nil {
		t.Fatalf("Probe = %+v, %v; want nil, nil", facts, err)
	}

	items, err := Scan(context.Background(), "4", root, prober, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if len(items) != 1 || items[0].Facts != nil {
		t.Fatalf("expected one item with nil Facts, got %+v", items)
	}
}

func TestParseFactsReadsFfprobeJSON(t *testing.T) {
	raw := []byte(`{
		"streams": [
			{"index": 0, "codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 800},
			{"index": 1, "codec_type": "audio", "codec_name": "eac3"},
			{"index": 2, "codec_type": "audio", "codec_name": "aac"},
			{"index": 3, "codec_type": "subtitle", "codec_name": "subrip"}
		],
		"format": {"format_name": "matroska,webm", "duration": "10200.500000"}
	}`)

	got, err := parseFacts(raw)
	if err != nil {
		t.Fatalf("parseFacts: %v", err)
	}

	want := &Facts{
		Duration:    10200.5,
		Container:   "matroska,webm",
		VideoCodec:  "hevc",
		AudioCodecs: []string{"eac3", "aac"},
		Width:       1920,
		Height:      800,
		VideoRange:  RangeSDR,
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "eac3"},
			{Index: 2, Codec: "aac"},
		},
		SubtitleStreams: []SubtitleStream{
			{Index: 3, Codec: "subrip"},
		},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// hdr10MKV is ffprobe 9.1's answer to the worker's query for an HDR10 HEVC
// MKV with two audio streams and one subtitle. ffmpeg has no PGS encoder, so
// the file carried SubRip and its codec_name was edited to hdmv_pgs_subtitle.
const hdr10MKV = `{
	"streams": [
		{
			"index": 0, "codec_name": "hevc", "profile": "Main 10", "codec_type": "video",
			"width": 3840, "height": 2160, "pix_fmt": "yuv420p10le", "color_transfer": "smpte2084",
			"r_frame_rate": "24000/1001", "avg_frame_rate": "24000/1001",
			"disposition": {"default": 0, "forced": 0}, "tags": {}
		},
		{
			"index": 1, "codec_name": "eac3", "codec_type": "audio", "channels": 6,
			"r_frame_rate": "0/0", "avg_frame_rate": "0/0",
			"disposition": {"default": 1, "forced": 0}, "tags": {"language": "eng"}
		},
		{
			"index": 2, "codec_name": "aac", "profile": "LC", "codec_type": "audio", "channels": 2,
			"r_frame_rate": "0/0", "avg_frame_rate": "0/0",
			"disposition": {"default": 0, "forced": 0}, "tags": {"language": "tur"}
		},
		{
			"index": 3, "codec_name": "hdmv_pgs_subtitle", "codec_type": "subtitle",
			"r_frame_rate": "0/0", "avg_frame_rate": "0/0",
			"disposition": {"default": 0, "forced": 1}, "tags": {"language": "eng"}
		}
	],
	"format": {"format_name": "matroska,webm", "duration": "1.023000", "bit_rate": "15224735"}
}`

func TestParseFactsReadsAnHDR10MKV(t *testing.T) {
	got, err := parseFacts([]byte(hdr10MKV))
	if err != nil {
		t.Fatalf("parseFacts: %v", err)
	}

	want := &Facts{
		Duration:     1.023,
		Container:    "matroska,webm",
		VideoCodec:   "hevc",
		AudioCodecs:  []string{"eac3", "aac"},
		Width:        3840,
		Height:       2160,
		Bitrate:      15224735,
		VideoProfile: "Main 10",
		BitDepth:     10,
		VideoRange:   RangeHDR10,
		FrameRate:    23.976,
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "eac3", Channels: 6, Language: "eng", Default: true},
			{Index: 2, Codec: "aac", Channels: 2, Language: "tur"},
		},
		SubtitleStreams: []SubtitleStream{
			{Index: 3, Codec: "hdmv_pgs_subtitle", Language: "eng", Forced: true},
		},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestParseFactsReadsTheVideoRange(t *testing.T) {
	cases := map[string]VideoRange{
		`{"index": 0, "codec_type": "video", "color_transfer": "arib-std-b67"}`: RangeHLG,
		`{"index": 0, "codec_type": "video", "color_transfer": "smpte2084",
			"side_data_list": [{"side_data_type": "DOVI configuration record"}]}`: RangeDV,
		`{"index": 0, "codec_type": "video", "color_transfer": "bt709",
			"side_data_list": [{"side_data_type": "Display Matrix"}]}`: RangeSDR,
		`{"index": 0, "codec_type": "audio"}`: "",
	}

	for stream, want := range cases {
		got, err := parseFacts([]byte(`{"streams": [` + stream + `], "format": {}}`))
		if err != nil {
			t.Fatalf("parseFacts(%s): %v", stream, err)
		}

		if got.VideoRange != want {
			t.Errorf("range of %s = %q, want %q", stream, got.VideoRange, want)
		}
	}
}

func TestBitDepthReadsThePixelFormat(t *testing.T) {
	cases := map[string]int{
		"yuv420p":     8,
		"yuvj420p":    8,
		"nv12":        8,
		"yuv420p10le": 10,
		"p010le":      10,
		"yuv422p10be": 10,
		"yuv444p12le": 12,
		"":            0,
	}

	for pixFmt, want := range cases {
		if got := bitDepth(pixFmt); got != want {
			t.Errorf("bitDepth(%q) = %d, want %d", pixFmt, got, want)
		}
	}
}

func TestParseFactsReadsTheFrameRate(t *testing.T) {
	cases := map[string]float64{
		`"avg_frame_rate": "25/1", "r_frame_rate": "50/1"`:      25,
		`"avg_frame_rate": "0/0", "r_frame_rate": "30000/1001"`: 29.97,
		`"avg_frame_rate": "0/0", "r_frame_rate": "0/0"`:        0,
	}

	for rates, want := range cases {
		got, err := parseFacts([]byte(`{"streams": [{"codec_type": "video", ` + rates + `}], "format": {}}`))
		if err != nil {
			t.Fatalf("parseFacts(%s): %v", rates, err)
		}

		if got.FrameRate != want {
			t.Errorf("frame rate of %s = %v, want %v", rates, got.FrameRate, want)
		}
	}
}

// TestParseFactsSkipsAnAttachedPicture holds the video facts to the stream
// ffmpeg maps as 0:V:0: cover art stored as an mjpeg stream ahead of the film
// is no video.
func TestParseFactsSkipsAnAttachedPicture(t *testing.T) {
	got, err := parseFacts([]byte(`{"streams": [
		{"index": 0, "codec_type": "video", "codec_name": "mjpeg", "width": 600, "height": 900,
			"disposition": {"attached_pic": 1}},
		{"index": 1, "codec_type": "video", "codec_name": "hevc", "width": 3840, "height": 2160,
			"avg_frame_rate": "24000/1001", "disposition": {"attached_pic": 0}}
	], "format": {}}`))
	if err != nil {
		t.Fatalf("parseFacts: %v", err)
	}

	if got.VideoCodec != "hevc" || got.Width != 3840 || got.FrameRate != 23.976 {
		t.Fatalf("video = %s %dpx at %v fps, want the hevc film", got.VideoCodec, got.Width, got.FrameRate)
	}

	if !strings.Contains(probeEntries, "attached_pic") {
		t.Fatalf("probeEntries %q do not ask for attached_pic", probeEntries)
	}
}

func TestParseFactsDropsAnUndefinedLanguage(t *testing.T) {
	got, err := parseFacts([]byte(`{"streams": [{"index": 1, "codec_type": "audio", "codec_name": "aac",
		"tags": {"language": "und"}}], "format": {}}`))
	if err != nil {
		t.Fatalf("parseFacts: %v", err)
	}

	if got.AudioStreams[0].Language != "" {
		t.Fatalf("language = %q, want empty for und", got.AudioStreams[0].Language)
	}
}

func TestParseFactsRejectsGarbage(t *testing.T) {
	if _, err := parseFacts([]byte("not json")); err == nil {
		t.Fatal("expected an error")
	}
}

func TestFFProbeReadsARealMP4(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	path := filepath.Join(t.TempDir(), "clip.mp4")
	cmd := exec.Command(
		ffmpeg, "-v", "error",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=10",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-c:v", "mpeg4", "-c:a", "aac", "-shortest", path,
	)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}

	facts, err := NewFFProbe().Probe(context.Background(), path)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	if facts == nil || facts.Duration <= 1 {
		t.Fatalf("expected a duration above 1 s, got %+v", facts)
	}

	if facts.Width != 320 || facts.Height != 240 || facts.VideoCodec != "mpeg4" {
		t.Fatalf("video facts wrong: %+v", facts)
	}

	if !reflect.DeepEqual(facts.AudioCodecs, []string{"aac"}) {
		t.Fatalf("audio codecs = %v", facts.AudioCodecs)
	}

	if facts.FrameRate != 10 || facts.BitDepth != 8 || facts.VideoRange != RangeSDR || facts.Bitrate <= 0 {
		t.Fatalf("extended video facts wrong: %+v", facts)
	}

	if len(facts.AudioStreams) != 1 || facts.AudioStreams[0].Index != 1 || facts.AudioStreams[0].Channels != 1 {
		t.Fatalf("audio streams = %+v", facts.AudioStreams)
	}

	t.Logf("QA: duration=%.3f container=%s video=%s %dx%d audio=%v",
		facts.Duration, facts.Container, facts.VideoCodec, facts.Width, facts.Height, facts.AudioCodecs)
}

func TestScanAttachesSidecarSubtitlesInTheVideosDirectory(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	writeFile(t, filepath.Join(root, "Movies", "Movie.mkv"), "movie")
	writeFile(t, filepath.Join(root, "Movies", "Movie.tr.srt"), "tr")
	writeFile(t, filepath.Join(root, "Movies", "Movie.en.forced.srt"), "en forced")
	writeFile(t, filepath.Join(root, "Movies", "Movie.default.ass"), "default")
	writeFile(t, filepath.Join(root, "Movies", "Other.srt"), "other")
	writeFile(t, filepath.Join(root, "Movies", "Movie 2.srt"), "movie 2")
	writeFile(t, filepath.Join(root, "Movies", "Movie.tr.txt"), "not a subtitle")
	writeFile(t, filepath.Join(root, "Movies", ".Movie.fr.srt"), "dot file")
	writeFile(t, filepath.Join(root, "Movies", "Subs", "Movie.de.srt"), "another directory")
	writeFile(t, filepath.Join(outside, "Movie.it.srt"), "outside")

	link := filepath.Join(root, "Movies", "Movie.it.srt")
	if err := os.Symlink(filepath.Join(outside, "Movie.it.srt"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	items, err := Scan(context.Background(), "4", root, nil, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if len(items) != 1 {
		t.Fatalf("expected one item, got %+v", items)
	}

	want := []Sidecar{
		{RawRel: "Movies/Movie.default.ass", Title: "ASS", Default: true},
		{RawRel: "Movies/Movie.en.forced.srt", Language: "en", Title: "SRT", Forced: true},
		{RawRel: "Movies/Movie.tr.srt", Language: "tr", Title: "SRT"},
	}

	if got := items[0].Subtitles; !reflect.DeepEqual(got, want) {
		t.Fatalf("sidecars = %+v, want %+v", got, want)
	}
}

func TestASidecarBelongsToTheVideoWithTheLongestMatchingStem(t *testing.T) {
	root := t.TempDir()

	writeFile(t, filepath.Join(root, "Movie.mkv"), "movie")
	writeFile(t, filepath.Join(root, "Movie.Extended.mkv"), "extended")
	writeFile(t, filepath.Join(root, "Movie.Extended.tr.srt"), "tr")
	writeFile(t, filepath.Join(root, "Movie.en.SRT"), "en")

	items, err := Scan(context.Background(), "4", root, nil, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	byRel := map[string][]Sidecar{}
	for _, item := range items {
		byRel[item.RawRel] = item.Subtitles
	}

	if got := byRel["Movie.Extended.mkv"]; len(got) != 1 || got[0].RawRel != "Movie.Extended.tr.srt" {
		t.Fatalf("Movie.Extended.mkv sidecars = %+v", got)
	}

	if got := byRel["Movie.mkv"]; len(got) != 1 || got[0].RawRel != "Movie.en.SRT" || got[0].Title != "SRT" {
		t.Fatalf("Movie.mkv sidecars = %+v", got)
	}
}

func TestParseSidecarReadsTheNameTokens(t *testing.T) {
	cases := []struct {
		name string
		want Sidecar
	}{
		{"Movie.srt", Sidecar{RawRel: "Movie.srt", Title: "SRT"}},
		{"Movie.TR.srt", Sidecar{RawRel: "Movie.TR.srt", Language: "tr", Title: "SRT"}},
		{"Movie.eng.vtt", Sidecar{RawRel: "Movie.eng.vtt", Language: "eng", Title: "VTT"}},
		{"Movie.foreign.tr.ssa", Sidecar{RawRel: "Movie.foreign.tr.ssa", Language: "tr", Title: "SSA", Forced: true}},
		{"Movie.en.sdh.srt", Sidecar{RawRel: "Movie.en.sdh.srt", Language: "en", Title: "SRT", HearingImpaired: true}},
		{"Movie.cc.srt", Sidecar{RawRel: "Movie.cc.srt", Title: "SRT", HearingImpaired: true}},
		{"Movie.hi.srt", Sidecar{RawRel: "Movie.hi.srt", Language: "hi", Title: "SRT"}},
		{"Movie.en.hi.srt", Sidecar{RawRel: "Movie.en.hi.srt", Language: "en", Title: "SRT", HearingImpaired: true}},
		{"Movie.hi.en.srt", Sidecar{RawRel: "Movie.hi.en.srt", Language: "en", Title: "SRT", HearingImpaired: true}},
		{"Movie.hi.sdh.srt", Sidecar{RawRel: "Movie.hi.sdh.srt", Language: "hi", Title: "SRT", HearingImpaired: true}},
		{
			"Movie.Director's Cut.en.srt",
			Sidecar{RawRel: "Movie.Director's Cut.en.srt", Language: "en", Title: "Director's Cut"},
		},
		{"Movie.Commentary.Crew.srt", Sidecar{RawRel: "Movie.Commentary.Crew.srt", Title: "Commentary Crew"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseSidecar("Movie", tc.name, tc.name); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseSidecar = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// countingProber counts Probe calls and answers with fixed facts.
type countingProber struct {
	facts *Facts
	calls int
}

func (p *countingProber) Probe(_ context.Context, _ string) (*Facts, error) {
	p.calls++

	return p.facts, nil
}

func TestScanReusesTheFactsOfAnUnchangedFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "one.mkv")
	writeFile(t, path, "1")

	facts := &Facts{Duration: 42, Container: "matroska"}

	first, err := Scan(context.Background(), "4", root, &countingProber{facts: facts}, nil)
	if err != nil {
		t.Fatalf("first Scan: %v", err)
	}

	// 1. Same size and mtime: the prober is not called and the facts carry over.
	prober := &countingProber{}

	second, err := Scan(context.Background(), "4", root, prober, first)
	if err != nil {
		t.Fatalf("second Scan: %v", err)
	}

	if prober.calls != 0 || !reflect.DeepEqual(second[0].Facts, facts) {
		t.Fatalf("calls = %d, facts = %+v; want 0 calls and the earlier facts", prober.calls, second[0].Facts)
	}

	// 2. A changed mtime probes again.
	later := time.Unix(first[0].MTime+60, 0)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	if _, err := Scan(context.Background(), "4", root, prober, first); err != nil || prober.calls != 1 {
		t.Fatalf("calls = %d, err = %v; want one probe of the changed file", prober.calls, err)
	}
}

func TestScanProbesAgainAFileWhoseEarlierProbeFailed(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "one.mkv"), "1")

	// 1. The first probe fails: the item has no facts.
	first, err := Scan(context.Background(), "4", root, &fakeProber{err: errors.New("ffprobe failed")}, nil)
	if err != nil || first[0].Facts != nil {
		t.Fatalf("first Scan = %+v, %v; want nil Facts", first, err)
	}

	// 2. The unchanged file is probed again rather than keeping the nil facts.
	facts := &Facts{Duration: 42, Container: "matroska"}
	prober := &countingProber{facts: facts}

	second, err := Scan(context.Background(), "4", root, prober, first)
	if err != nil {
		t.Fatalf("second Scan: %v", err)
	}

	if prober.calls != 1 || !reflect.DeepEqual(second[0].Facts, facts) {
		t.Fatalf("calls = %d, facts = %+v; want one probe and its facts", prober.calls, second[0].Facts)
	}
}

func TestIsSubtitleUsesTheAllowlist(t *testing.T) {
	for _, name := range []string{"a.srt", "a.ASS", "a.ssa", "a.vtt"} {
		if !IsSubtitle(name) {
			t.Errorf("IsSubtitle(%q) = false", name)
		}
	}

	for _, name := range []string{"a.mkv", "a.sub", "a.idx", "a.txt", "srt", ""} {
		if IsSubtitle(name) {
			t.Errorf("IsSubtitle(%q) = true", name)
		}
	}
}

func TestIsVideoUsesTheAllowlist(t *testing.T) {
	for _, name := range []string{
		"a.mkv", "a.MP4", "a.m4v", "a.avi", "a.mov", "a.webm", "a.ts", "a.m2ts", "a.mpg", "a.mpeg", "a.wmv", "a.flv",
	} {
		if !IsVideo(name) {
			t.Errorf("IsVideo(%q) = false", name)
		}
	}

	for _, name := range []string{"a.txt", "a.srt", "a.jpg", "mkv", "a", ""} {
		if IsVideo(name) {
			t.Errorf("IsVideo(%q) = true", name)
		}
	}
}

func TestContentTypeMapsExtensions(t *testing.T) {
	cases := map[string]string{
		"a.mkv":  "video/x-matroska",
		"a.MP4":  "video/mp4",
		"a.webm": "video/webm",
		"a.ts":   "video/mp2t",
		"a.m2ts": "video/mp2t",
		"a.txt":  "application/octet-stream",
	}

	for name, want := range cases {
		if got := ContentType(name); got != want {
			t.Errorf("ContentType(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestIndexPutLookupRemove(t *testing.T) {
	index := NewIndex()

	index.Put("4", "/media/movies", []Item{
		{
			PathHash:  "aa",
			RawRel:    "Heat.mkv",
			Size:      100,
			Facts:     &Facts{Duration: 7.5},
			Subtitles: []Sidecar{{RawRel: "Heat.tr.srt", Language: "tr", Title: "SRT"}},
		},
		{PathHash: "bb", RawRel: "Arrival.mp4", Size: 200},
	})
	index.Put("5", "/media/shows", []Item{
		{PathHash: "cc", RawRel: "Pilot.mkv", Size: 300},
	})

	got, ok := index.Lookup("4", "aa")
	want := Entry{
		FolderID:  "4",
		Root:      "/media/movies",
		RawRel:    "Heat.mkv",
		Size:      100,
		Duration:  7.5,
		Facts:     &Facts{Duration: 7.5},
		Subtitles: []Sidecar{{RawRel: "Heat.tr.srt", Language: "tr", Title: "SRT"}},
	}

	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("Lookup(4, aa) = %+v, %v; want %+v", got, ok, want)
	}

	if got, _ := index.Lookup("4", "bb"); got.Duration != 0 || got.Facts != nil {
		t.Fatalf("unknown facts must give a zero duration and nil Facts, got %+v", got)
	}

	if _, ok := index.Lookup("4", "zz"); ok {
		t.Fatal("unknown hash must not be found")
	}

	if _, ok := index.Lookup("5", "aa"); ok {
		t.Fatal("a hash must not be found through another folder")
	}

	index.Remove("4")

	if _, ok := index.Lookup("4", "aa"); ok {
		t.Fatal("removed folder entry still found")
	}

	if _, ok := index.Lookup("5", "cc"); !ok {
		t.Fatal("other folder entry must survive Remove")
	}
}

func TestIndexKeepsTheSamePathHashApartPerFolder(t *testing.T) {
	index := NewIndex()

	index.Put("4", "/media/a", []Item{{PathHash: "aa", RawRel: "Heat.mkv", Size: 1}})
	index.Put("5", "/media/b", []Item{{PathHash: "aa", RawRel: "Heat.mkv", Size: 2}})

	if got, ok := index.Lookup("4", "aa"); !ok || got.Root != "/media/a" {
		t.Fatalf("Lookup(4, aa) = %+v, %v; want the entry under /media/a", got, ok)
	}

	if got, ok := index.Lookup("5", "aa"); !ok || got.Root != "/media/b" {
		t.Fatalf("Lookup(5, aa) = %+v, %v; want the entry under /media/b", got, ok)
	}

	index.Remove("5")

	if got, ok := index.Lookup("4", "aa"); !ok || got.Root != "/media/a" {
		t.Fatalf("after Remove(5), Lookup(4, aa) = %+v, %v; want it kept", got, ok)
	}
}

func TestIndexPutReplacesTheFoldersEntries(t *testing.T) {
	index := NewIndex()

	index.Put("4", "/media", []Item{{PathHash: "aa", RawRel: "old.mkv"}})
	index.Put("4", "/media", []Item{{PathHash: "bb", RawRel: "new.mkv"}})

	if _, ok := index.Lookup("4", "aa"); ok {
		t.Fatal("a file gone from the rescan must leave the index")
	}

	if _, ok := index.Lookup("4", "bb"); !ok {
		t.Fatal("a rescanned file must be indexed")
	}
}

func TestIndexIsSafeForConcurrentUse(t *testing.T) {
	index := NewIndex()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			folder := string(rune('a' + i))
			for range 200 {
				index.Put(folder, "/media", []Item{{PathHash: folder, RawRel: "x.mkv"}})
				index.Lookup(folder, folder)
				index.Remove(folder)
			}
		}()
	}

	wg.Wait()
}
