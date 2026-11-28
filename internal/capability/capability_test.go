package capability

import (
	"context"
	"encoding/json"
	"reflect"
	"runtime"
	"testing"
	"time"
)

const ffmpegEncoders = `Encoders:
 V..... = Video
 ------
 V....D libx264              libx264 H.264 (codec h264)
 V....D h264_videotoolbox    VideoToolbox H.264 Encoder (codec h264)
 V....D hevc_nvenc           NVIDIA NVENC hevc encoder (codec hevc)
 V....D h264_vaapi           H.264/AVC (VAAPI) (codec h264)
 V....D mpeg4                MPEG-4 part 2
 A....D aac                  AAC (Advanced Audio Coding)
 A....D aac_at               aac (AudioToolbox) (codec aac)
`

func TestParseHWEncodersKeepsOnlyHardwareVideoEncoders(t *testing.T) {
	got := parseHWEncoders(ffmpegEncoders)
	want := []string{"h264_vaapi", "h264_videotoolbox", "hevc_nvenc"}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseHWEncodersOfNothingIsEmpty(t *testing.T) {
	if got := parseHWEncoders(""); len(got) != 0 {
		t.Fatalf("expected no encoders, got %v", got)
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

	if got.HWEncoders == nil || len(got.HWEncoders) != 0 {
		t.Fatalf("without ffmpeg HWEncoders must be an empty list, got %#v", got.HWEncoders)
	}

	if got.HashMBps <= 0 {
		t.Fatalf("expected positive hash throughput, got %v", got.HashMBps)
	}
}

func TestCapabilityJSONUsesSnakeCase(t *testing.T) {
	raw, err := json.Marshal(Capability{
		OS:         "darwin",
		Arch:       "arm64",
		CPUs:       8,
		HWEncoders: []string{"h264_videotoolbox"},
		HashMBps:   512.5,
		Depth:      DepthShort,
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	for _, key := range []string{"os", "arch", "cpus", "hw_encoders", "hash_mbps", "depth"} {
		if _, ok := got[key]; !ok {
			t.Errorf("missing key %q in %s", key, raw)
		}
	}
}
