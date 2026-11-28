// Package capability describes what this machine can do, for the cloud to
// decide where a future transcode or hash job should run.
package capability

import (
	"context"
	"crypto/sha256"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"
)

// DepthShort marks a probe that takes seconds and runs no real workload.
const DepthShort = "short"

const (
	hashBenchDuration = 2 * time.Second
	hashBenchChunk    = 1 << 20
	ffmpegTimeout     = 10 * time.Second
)

// hwEncoderMarkers are the ffmpeg encoder name fragments that mean hardware.
var hwEncoderMarkers = []string{"_videotoolbox", "_nvenc", "_qsv", "_vaapi", "_amf", "_v4l2m2m", "_mf"}

// Capability is the opaque object the worker reports on poll.
type Capability struct {
	OS         string   `json:"os"`
	Arch       string   `json:"arch"`
	CPUs       int      `json:"cpus"`
	HWEncoders []string `json:"hw_encoders"`

	// HashMBps is sha256 throughput of one core in megabytes per second.
	HashMBps float64 `json:"hash_mbps"`
	Depth    string  `json:"depth"`
}

// Probe measures this machine. It spends about two seconds on the hash
// benchmark and reports no hardware encoders when ffmpeg is absent. It stops
// early when ctx is cancelled.
func Probe(ctx context.Context) Capability {
	return Capability{
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		CPUs:       runtime.NumCPU(),
		HWEncoders: hwEncoders(ctx),
		HashMBps:   measureHash(ctx, hashBenchDuration),
		Depth:      DepthShort,
	}
}

// hwEncoders asks ffmpeg for its encoders. Absent or failing ffmpeg is a
// normal machine without transcoding, so it gives an empty list.
func hwEncoders(ctx context.Context) []string {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return []string{}
	}

	ctx, cancel := context.WithTimeout(ctx, ffmpegTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-encoders").Output()
	if err != nil {
		return []string{}
	}

	return parseHWEncoders(string(out))
}

// parseHWEncoders keeps the hardware video encoders of `ffmpeg -encoders`
// output, sorted by name.
func parseHWEncoders(output string) []string {
	found := []string{}

	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[0], "V") {
			continue
		}

		for _, marker := range hwEncoderMarkers {
			if strings.HasSuffix(fields[1], marker) {
				found = append(found, fields[1])

				break
			}
		}
	}

	sort.Strings(found)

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
