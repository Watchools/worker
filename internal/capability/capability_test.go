package capability

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const ffmpegEncoders = `Encoders:
 V..... = Video
 ------
 V....D libx264              libx264 H.264 (codec h264)
 V....D h264_videotoolbox    VideoToolbox H.264 Encoder (codec h264)
 V....D hevc_videotoolbox    VideoToolbox H.265 Encoder (codec hevc)
 V....D h264_vaapi           H.264/AVC (VAAPI) (codec h264)
 V....D mpeg4                MPEG-4 part 2
 A....D aac                  AAC (Advanced Audio Coding)
 A....D aac_at               aac (AudioToolbox) (codec aac)
`

// fakeFFmpeg answers -encoders with its listing and a test encode with the
// output or failure configured for the encoder, recording every call.
type fakeFFmpeg struct {
	mu       sync.Mutex
	listing  string
	outputs  map[string]string
	failures map[string]bool
	calls    [][]string
	deadline []time.Duration
}

func (f *fakeFFmpeg) run(ctx context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, args)

	if slices.Contains(args, "-encoders") {
		return []byte(f.listing), nil
	}

	if deadline, ok := ctx.Deadline(); ok {
		f.deadline = append(f.deadline, time.Until(deadline))
	}

	name := args[slices.Index(args, "-c:v")+1]
	if f.failures[name] {
		return []byte("Error while opening encoder"), errors.New("exit status 1")
	}

	return []byte(f.outputs[name]), nil
}

func (f *fakeFFmpeg) encodeCall(name string) []string {
	for _, call := range f.calls {
		if index := slices.Index(call, "-c:v"); index >= 0 && call[index+1] == name {
			return call
		}
	}

	return nil
}

func TestMeasureEncodersKeepsOnlyEncodersThatPassATestEncode(t *testing.T) {
	fake := &fakeFFmpeg{
		listing: ffmpegEncoders,
		outputs: map[string]string{
			"h264_videotoolbox": "frame=   60 fps= 98 q=-0.0 size=N/A\rframe=  120 fps=143.2 q=-0.0 Lsize=N/A\n",
			"h264_vaapi":        "frame=  120 fps=210 q=-0.0 Lsize=N/A\n",
			"libx264":           "frame=  107 fps= 71 q=29.0\rframe=  120 fps= 77 q=-1.0 Lsize=N/A\n",
		},
		failures: map[string]bool{
			"hevc_videotoolbox": true,
		},
	}

	got := measureEncoders(context.Background(), "/usr/bin/ffmpeg", fake.run)
	want := []Encoder{
		{Name: "h264_videotoolbox", Codec: "h264", HW: true, FPS1080p: 143.2},
		{Name: "h264_vaapi", Codec: "h264", HW: true, FPS1080p: 210},
		{Name: "libx264", Codec: "h264", HW: false, FPS1080p: 77},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestMeasureEncodersRunsTheBoundedTestEncode(t *testing.T) {
	fake := &fakeFFmpeg{
		listing: ffmpegEncoders,
		outputs: map[string]string{},
	}

	measureEncoders(context.Background(), "/usr/bin/ffmpeg", fake.run)

	call := strings.Join(fake.encodeCall("libx264"), " ")
	for _, part := range []string{
		"-f lavfi -i testsrc2=size=1920x1080:rate=30",
		"-frames:v 120",
		"-c:v libx264 -f null -",
	} {
		if !strings.Contains(call, part) {
			t.Fatalf("libx264 test encode %q lacks %q", call, part)
		}
	}

	vaapi := strings.Join(fake.encodeCall("h264_vaapi"), " ")
	if !strings.Contains(vaapi, "-vaapi_device /dev/dri/renderD128 -f lavfi -i") ||
		!strings.Contains(vaapi, "-vf format=nv12,hwupload -c:v h264_vaapi") {
		t.Fatalf("vaapi test encode lacks its device init: %q", vaapi)
	}

	for _, remaining := range fake.deadline {
		if remaining <= 0 || remaining > 20*time.Second {
			t.Fatalf("a test encode must run under a 20 s deadline, got %v", remaining)
		}
	}
}

func TestQSVTestEncodeInitialisesItsDevice(t *testing.T) {
	fake := &fakeFFmpeg{
		listing: " V....D h264_qsv             H.264 (Intel Quick Sync Video) (codec h264)\n",
		outputs: map[string]string{},
	}

	measureEncoders(context.Background(), "/usr/bin/ffmpeg", fake.run)

	call := strings.Join(fake.encodeCall("h264_qsv"), " ")
	if !strings.Contains(call, "-init_hw_device qsv=hw -filter_hw_device hw -f lavfi -i") ||
		!strings.Contains(call, "-vf hwupload=extra_hw_frames=64,format=qsv -c:v h264_qsv") {
		t.Fatalf("qsv test encode lacks its device init: %q", call)
	}
}

func TestMeasureEncodersNeverTestsAnEncoderFFmpegDoesNotList(t *testing.T) {
	fake := &fakeFFmpeg{
		listing: " V....D libx264              libx264 H.264 (codec h264)\n",
		outputs: map[string]string{
			"libx264": "frame=  120 fps= 77 q=-1.0\n",
		},
	}

	got := measureEncoders(context.Background(), "/usr/bin/ffmpeg", fake.run)

	if len(fake.calls) != 2 || len(got) != 1 || got[0].Name != "libx264" {
		t.Fatalf("calls = %v, encoders = %+v; want the listing and one libx264 encode", fake.calls, got)
	}
}

func TestMeasureEncodersFallsBackToWallTimeWhenFFmpegReportsZero(t *testing.T) {
	fake := &fakeFFmpeg{
		listing: " V....D libx264              libx264 H.264 (codec h264)\n",
		outputs: map[string]string{
			"libx264": "frame=  120 fps=0.0 q=-1.0 Lsize=N/A\n",
		},
	}

	got := measureEncoders(context.Background(), "/usr/bin/ffmpeg", fake.run)

	if len(got) != 1 || got[0].FPS1080p <= 0 {
		t.Fatalf("encoders = %+v; want libx264 with a positive fps", got)
	}
}

func TestMeasureEncodersOfAFailingListingIsEmpty(t *testing.T) {
	failing := func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("exit status 1")
	}

	got := measureEncoders(context.Background(), "/usr/bin/ffmpeg", failing)

	if got == nil || len(got) != 0 {
		t.Fatalf("expected an empty list, got %#v", got)
	}
}

func TestMeasureEncodersStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	fake := &fakeFFmpeg{
		listing: ffmpegEncoders,
		outputs: map[string]string{},
	}

	if got := measureEncoders(ctx, "/usr/bin/ffmpeg", fake.run); len(got) != 0 {
		t.Fatalf("a cancelled probe must report no encoders, got %+v", got)
	}
}

func TestParseFPSReadsTheLastProgressLine(t *testing.T) {
	cases := map[string]float64{
		"frame=  120 fps= 77 q=-1.0 Lsize=N/A":                    77,
		"frame=   60 fps= 98 q=0\rframe=  120 fps=143.2 q=0\n":    143.2,
		"frame=  120 fps=0.0 q=-0.0 Lsize=N/A elapsed=0:00:00.95": 0,
		"Error while opening encoder":                             0,
		"":                                                        0,
	}

	for output, want := range cases {
		if got := parseFPS(output); got != want {
			t.Errorf("parseFPS(%q) = %v, want %v", output, got, want)
		}
	}
}

func TestParseVideoEncodersKeepsVideoEncoderNames(t *testing.T) {
	got := parseVideoEncoders(ffmpegEncoders)

	for _, name := range []string{"libx264", "h264_videotoolbox", "hevc_videotoolbox", "h264_vaapi", "mpeg4"} {
		if !got[name] {
			t.Errorf("missing video encoder %q in %v", name, got)
		}
	}

	if got["aac"] || got["aac_at"] || got["------"] {
		t.Fatalf("audio encoders or headers leaked in: %v", got)
	}
}

func TestMeasureHashReportsPositiveThroughput(t *testing.T) {
	if got := measureHash(context.Background(), 50*time.Millisecond); got <= 0 {
		t.Fatalf("expected positive throughput, got %v", got)
	}
}

func TestMeasureHashStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	measureHash(ctx, 5*time.Second)

	if time.Since(start) > time.Second {
		t.Fatal("measureHash ignored the cancelled context")
	}
}

func TestProbeFillsTheShortCapability(t *testing.T) {
	t.Setenv("PATH", "")

	got := Probe(context.Background())

	if got.OS != runtime.GOOS || got.Arch != runtime.GOARCH || got.CPUs != runtime.NumCPU() {
		t.Fatalf("platform facts wrong: %+v", got)
	}

	if got.Depth != DepthShort {
		t.Fatalf("depth = %q, want %q", got.Depth, DepthShort)
	}

	if got.Encoders == nil || len(got.Encoders) != 0 {
		t.Fatalf("without ffmpeg Encoders must be an empty list, got %#v", got.Encoders)
	}

	if got.HashMBps <= 0 {
		t.Fatalf("expected positive hash throughput, got %v", got.HashMBps)
	}
}

func TestCapabilityJSONUsesSnakeCase(t *testing.T) {
	raw, err := json.Marshal(Capability{
		OS:   "darwin",
		Arch: "arm64",
		CPUs: 8,
		Encoders: []Encoder{
			{Name: "h264_videotoolbox", Codec: "h264", HW: true, FPS1080p: 143.2},
		},
		HashMBps: 512.5,
		Depth:    DepthShort,
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	for _, key := range []string{"os", "arch", "cpus", "encoders", "hash_mbps", "depth"} {
		if _, ok := got[key]; !ok {
			t.Errorf("missing key %q in %s", key, raw)
		}
	}

	if _, ok := got["hw_encoders"]; ok {
		t.Errorf("hw_encoders must be gone: %s", raw)
	}

	encoders, _ := got["encoders"].([]any)
	encoder, _ := encoders[0].(map[string]any)
	if encoder["name"] != "h264_videotoolbox" || encoder["codec"] != "h264" || encoder["hw"] != true ||
		encoder["fps_1080p"] != 143.2 {
		t.Fatalf("encoder wire shape = %v", encoder)
	}
}
