// Package capability describes what this machine can do, for the cloud to
// decide where a future transcode or hash job should run.
package capability

import (
	"context"
	"crypto/sha256"
	"math"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// DepthShort marks a probe that takes seconds and runs no real workload.
const DepthShort = "short"

const (
	hashBenchDuration = 2 * time.Second
	hashBenchChunk    = 1 << 20
	listTimeout       = 10 * time.Second

	encodeTimeout = 20 * time.Second
	encodeFrames  = 120
	encodeSource  = "testsrc2=size=1920x1080:rate=30"
)

// Encoder is a video encoder that passed a test encode on this machine.
type Encoder struct {
	// Name is the ffmpeg encoder name, e.g. h264_videotoolbox.
	Name string `json:"name"`
	// Codec is the codec it produces: h264 or hevc.
	Codec string `json:"codec"`
	HW    bool   `json:"hw"`
	// FPS1080p is the test encode's throughput in frames per second at
	// 1080p. The test source is generated on the CPU, so a fast hardware
	// encoder can read lower than it is.
	FPS1080p float64 `json:"fps_1080p"`
}

// Capability is the object the worker reports on poll.
type Capability struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
	CPUs int    `json:"cpus"`
	// Encoders are the candidates that passed a test encode, in candidate
	// order (hardware first, libx264 last); never nil.
	Encoders []Encoder `json:"encoders"`

	// HashMBps is sha256 throughput of one core in megabytes per second.
	HashMBps float64 `json:"hash_mbps"`
	Depth    string  `json:"depth"`
}

// candidate is an encoder worth a test encode, with the device setup it
// needs: device args go before the input, filter is the -vf chain.
type candidate struct {
	name   string
	codec  string
	hw     bool
	device []string
	filter string
}

var (
	vaapiDevice = []string{"-vaapi_device", "/dev/dri/renderD128"}
	qsvDevice   = []string{"-init_hw_device", "qsv=hw", "-filter_hw_device", "hw"}
)

const (
	vaapiFilter = "format=nv12,hwupload"
	qsvFilter   = "hwupload=extra_hw_frames=64,format=qsv"
)

var candidates = []candidate{
	{name: "h264_videotoolbox", codec: "h264", hw: true},
	{name: "hevc_videotoolbox", codec: "hevc", hw: true},
	{name: "h264_qsv", codec: "h264", hw: true, device: qsvDevice, filter: qsvFilter},
	{name: "hevc_qsv", codec: "hevc", hw: true, device: qsvDevice, filter: qsvFilter},
	{name: "h264_vaapi", codec: "h264", hw: true, device: vaapiDevice, filter: vaapiFilter},
	{name: "hevc_vaapi", codec: "hevc", hw: true, device: vaapiDevice, filter: vaapiFilter},
	{name: "h264_nvenc", codec: "h264", hw: true},
	{name: "hevc_nvenc", codec: "hevc", hw: true},
	{name: "h264_v4l2m2m", codec: "h264", hw: true},
	{name: "hevc_v4l2m2m", codec: "hevc", hw: true},
	{name: "libx264", codec: "h264"},
}

// execFunc runs binary with args and returns its combined output.
type execFunc func(ctx context.Context, binary string, args ...string) ([]byte, error)

func runCombined(ctx context.Context, binary string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, binary, args...).CombinedOutput()
}

// Probe measures this machine once: about two seconds of hash benchmark plus
// one test encode of at most 20 seconds per candidate encoder ffmpeg lists.
// Without ffmpeg it reports no encoders. It stops early when ctx is
// cancelled.
func Probe(ctx context.Context) Capability {
	encoders := []Encoder{}

	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		encoders = measureEncoders(ctx, ffmpeg, runCombined)
	}

	return Capability{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		CPUs:     runtime.NumCPU(),
		Encoders: encoders,
		HashMBps: measureHash(ctx, hashBenchDuration),
		Depth:    DepthShort,
	}
}

// measureEncoders test-encodes every candidate ffmpeg lists and keeps the
// ones that succeed. A failing listing or encode is a machine without that
// encoder, never an error.
func measureEncoders(ctx context.Context, ffmpeg string, run execFunc) []Encoder {
	passed := []Encoder{}

	listCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()

	out, err := run(listCtx, ffmpeg, "-hide_banner", "-encoders")
	if err != nil {
		return passed
	}

	listed := parseVideoEncoders(string(out))

	for _, encoder := range candidates {
		if ctx.Err() != nil {
			return passed
		}

		if !listed[encoder.name] {
			continue
		}

		if fps, ok := testEncode(ctx, ffmpeg, run, encoder); ok {
			passed = append(passed, Encoder{
				Name:     encoder.name,
				Codec:    encoder.codec,
				HW:       encoder.hw,
				FPS1080p: fps,
			})
		}
	}

	return passed
}

// testEncode encodes 120 generated 1080p frames to nowhere. The fps is
// ffmpeg's final progress figure; ffmpeg prints 0 for a run under one
// second, so frames over wall time stand in for it then.
func testEncode(ctx context.Context, ffmpeg string, run execFunc, encoder candidate) (float64, bool) {
	ctx, cancel := context.WithTimeout(ctx, encodeTimeout)
	defer cancel()

	args := []string{
		"-hide_banner",
		"-nostdin",
	}
	args = append(args, encoder.device...)
	args = append(args,
		"-f", "lavfi",
		"-i", encodeSource,
		"-frames:v", strconv.Itoa(encodeFrames),
	)

	if encoder.filter != "" {
		args = append(args, "-vf", encoder.filter)
	}

	args = append(args,
		"-c:v", encoder.name,
		"-f", "null",
		"-",
	)

	start := time.Now()

	out, err := run(ctx, ffmpeg, args...)
	if err != nil {
		return 0, false
	}

	fps := parseFPS(string(out))
	if fps <= 0 {
		fps = encodeFrames / max(time.Since(start).Seconds(), 1e-3)
	}

	return math.Round(fps*10) / 10, true
}

// parseFPS reads the fps of ffmpeg's last progress line, 0 when there is
// none.
func parseFPS(output string) float64 {
	at := strings.LastIndex(output, "fps=")
	if at < 0 {
		return 0
	}

	fields := strings.Fields(output[at+len("fps="):])
	if len(fields) == 0 {
		return 0
	}

	fps, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}

	return fps
}

// parseVideoEncoders gives the video encoder names of `ffmpeg -encoders`
// output.
func parseVideoEncoders(output string) map[string]bool {
	found := map[string]bool{}

	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		// The legend line " V..... = Video" has the flag shape too.
		if len(fields) < 2 || len(fields[0]) != 6 || !strings.HasPrefix(fields[0], "V") || fields[1] == "=" {
			continue
		}

		found[fields[1]] = true
	}

	return found
}

// measureHash hashes a buffer in a loop for d and returns megabytes per
// second, or 0 when ctx ends before a single chunk was hashed.
func measureHash(ctx context.Context, d time.Duration) float64 {
	chunk := make([]byte, hashBenchChunk)
	hasher := sha256.New()
	start := time.Now()

	var bytes int

	for time.Since(start) < d && ctx.Err() == nil {
		hasher.Write(chunk)

		bytes += len(chunk)
	}

	elapsed := time.Since(start).Seconds()
	if bytes == 0 || elapsed == 0 {
		return 0
	}

	return float64(bytes) / 1e6 / elapsed
}
