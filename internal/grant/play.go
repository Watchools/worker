package grant

import (
	"fmt"
	"slices"
)

// Mode says how the worker turns the file into what the client plays.
type Mode string

const (
	// ModeDirect serves the file as it is.
	ModeDirect Mode = "direct"
	// ModeRemux rewraps the streams into HLS segments.
	ModeRemux Mode = "remux"
	// ModeTranscode re-encodes at least one stream into HLS segments.
	ModeTranscode Mode = "transcode"
)

// Segment is the HLS segment container.
type Segment string

const (
	SegmentTS   Segment = "ts"
	SegmentFMP4 Segment = "fmp4"
)

// VideoCodec is the video stream's output codec; VideoCopy keeps the source.
type VideoCodec string

const (
	VideoCopy VideoCodec = "copy"
	VideoH264 VideoCodec = "h264"
	VideoHEVC VideoCodec = "hevc"
)

// AudioCodec is the audio stream's output codec; AudioCopy keeps the source.
type AudioCodec string

const (
	AudioCopy AudioCodec = "copy"
	AudioAAC  AudioCodec = "aac"
)

// Bounds of the play claim. A signed value outside them is refused rather
// than clamped, because the backend decided it and a clamp would play
// something nobody chose.
const (
	maxHeight       = 4320
	maxKbps         = 200000
	maxChannels     = 8
	maxStreamIndex  = 63
	maxSubtitleList = 16
)

// Play is the backend's decision a stream grant carries: what the worker
// produces for this one session.
type Play struct {
	Mode    Mode      `json:"mode"`
	Segment Segment   `json:"segment"`
	Video   PlayVideo `json:"video"`
	Audio   PlayAudio `json:"audio"`
	// Subs are embedded text subtitle stream indexes to extract as WebVTT.
	Subs []int `json:"subs"`
}

// PlayVideo is the video output. Height and Kbps are 0 with VideoCopy.
type PlayVideo struct {
	Codec VideoCodec `json:"codec"`
	// Height is the capped output height in pixels, 0..4320.
	Height int `json:"height"`
	// Kbps is the target bitrate in kilobits per second, 0..200000.
	Kbps int `json:"kbps"`
}

// PlayAudio is the audio output. Kbps is 0 with AudioCopy.
type PlayAudio struct {
	// Index is the source audio stream index, 0..63.
	Index int        `json:"index"`
	Codec AudioCodec `json:"codec"`
	// Channels is the output channel count, 0..8; 0 keeps the source layout.
	Channels int `json:"channels"`
	// Kbps is the target bitrate in kilobits per second, 0..200000.
	Kbps int `json:"kbps"`
}

// validate refuses a play outside the closed enums and bounds with an error
// wrapping ErrMalformed.
func (p Play) validate() error {
	switch {
	case !slices.Contains([]Mode{ModeDirect, ModeRemux, ModeTranscode}, p.Mode):
		return fmt.Errorf("%w: play mode %q", ErrMalformed, p.Mode)
	case !slices.Contains([]Segment{SegmentTS, SegmentFMP4}, p.Segment):
		return fmt.Errorf("%w: play segment %q", ErrMalformed, p.Segment)
	}

	if err := p.Video.validate(); err != nil {
		return err
	}

	if err := p.Audio.validate(); err != nil {
		return err
	}

	if len(p.Subs) > maxSubtitleList {
		return fmt.Errorf("%w: %d play subs", ErrMalformed, len(p.Subs))
	}

	for _, index := range p.Subs {
		if !within(index, maxStreamIndex) {
			return fmt.Errorf("%w: play sub index %d", ErrMalformed, index)
		}
	}

	return nil
}

func (v PlayVideo) validate() error {
	switch {
	case !slices.Contains([]VideoCodec{VideoCopy, VideoH264, VideoHEVC}, v.Codec):
		return fmt.Errorf("%w: play video codec %q", ErrMalformed, v.Codec)
	case !within(v.Height, maxHeight) || !within(v.Kbps, maxKbps):
		return fmt.Errorf("%w: play video height %d kbps %d", ErrMalformed, v.Height, v.Kbps)
	case v.Codec == VideoCopy && (v.Height != 0 || v.Kbps != 0):
		return fmt.Errorf("%w: play video copy with a height or kbps", ErrMalformed)
	}

	return nil
}

func (a PlayAudio) validate() error {
	switch {
	case !slices.Contains([]AudioCodec{AudioCopy, AudioAAC}, a.Codec):
		return fmt.Errorf("%w: play audio codec %q", ErrMalformed, a.Codec)
	case !within(a.Index, maxStreamIndex) || !within(a.Channels, maxChannels) || !within(a.Kbps, maxKbps):
		return fmt.Errorf("%w: play audio index %d channels %d kbps %d", ErrMalformed, a.Index, a.Channels, a.Kbps)
	case a.Codec == AudioCopy && a.Kbps != 0:
		return fmt.Errorf("%w: play audio copy with a kbps", ErrMalformed)
	}

	return nil
}

func within(n, upper int) bool {
	return n >= 0 && n <= upper
}
