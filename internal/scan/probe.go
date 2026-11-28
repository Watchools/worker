package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"time"
)

const probeTimeout = 15 * time.Second

// Facts are the media facts ffprobe reports for one file.
type Facts struct {
	// Duration is in seconds.
	Duration float64
	// Container is ffprobe's format_name, e.g. "matroska,webm".
	Container   string
	VideoCodec  string
	AudioCodecs []string
	Width       int
	Height      int
}

// Prober reads media facts from a file.
type Prober interface {
	// Probe returns nil Facts and a nil error when facts are not available
	// on this machine (no ffprobe installed).
	Probe(ctx context.Context, path string) (*Facts, error)
}

// FFProbe is the ffprobe-backed Prober.
type FFProbe struct {
	binary string
}

// NewFFProbe looks ffprobe up on PATH once. Without it the prober still
// works and reports nil facts for every file.
func NewFFProbe() *FFProbe {
	binary, err := exec.LookPath("ffprobe")
	if err != nil {
		return &FFProbe{}
	}

	return &FFProbe{binary: binary}
}

// Probe runs ffprobe on path with a 15 second timeout. An absent ffprobe
// gives (nil, nil); a file ffprobe cannot read gives an error.
func (p *FFProbe) Probe(ctx context.Context, path string) (*Facts, error) {
	if p.binary == "" {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	cmd := exec.CommandContext(
		ctx, p.binary,
		"-v", "error",
		"-of", "json",
		"-show_entries", "format=duration,format_name:stream=index,codec_type,codec_name,width,height",
		"--", path,
	)

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w", path, err)
	}

	return parseFacts(out)
}

type ffprobeOutput struct {
	Streams []struct {
		CodecType string `json:"codec_type"`
		CodecName string `json:"codec_name"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
	} `json:"streams"`
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
	} `json:"format"`
}

// parseFacts decodes ffprobe json. ffprobe reports the duration as a string
// and omits it for some containers, which leaves Duration 0.
func parseFacts(raw []byte) (*Facts, error) {
	var decoded ffprobeOutput
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("decode ffprobe output: %w", err)
	}

	facts := &Facts{Container: decoded.Format.FormatName}

	if decoded.Format.Duration != "" {
		duration, err := strconv.ParseFloat(decoded.Format.Duration, 64)
		if err != nil {
			return nil, fmt.Errorf("parse ffprobe duration %q: %w", decoded.Format.Duration, err)
		}

		facts.Duration = duration
	}

	for _, stream := range decoded.Streams {
		switch {
		case stream.CodecType == "video" && facts.VideoCodec == "":
			facts.VideoCodec = stream.CodecName
			facts.Width = stream.Width
			facts.Height = stream.Height
		case stream.CodecType == "audio":
			facts.AudioCodecs = append(facts.AudioCodecs, stream.CodecName)
		}
	}

	return facts, nil
}
