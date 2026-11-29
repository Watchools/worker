package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const probeTimeout = 15 * time.Second

// probeEntries is the -show_entries query; parseFacts reads exactly these.
const probeEntries = "format=duration,format_name,bit_rate" +
	":stream=index,codec_type,codec_name,profile,width,height,pix_fmt,color_transfer," +
	"avg_frame_rate,r_frame_rate,channels" +
	":stream_tags=language" +
	":stream_disposition=default,forced,attached_pic" +
	":stream_side_data=side_data_type"

// doviSideData is ffmpeg's name for the Dolby Vision configuration record.
const doviSideData = "DOVI configuration record"

// VideoRange is the dynamic range of the video stream.
type VideoRange string

const (
	RangeSDR   VideoRange = "sdr"
	RangeHDR10 VideoRange = "hdr10"
	RangeHLG   VideoRange = "hlg"
	RangeDV    VideoRange = "dv"
)

// AudioStream is one audio stream; Index is ffprobe's stream index in the
// file, the number a stream grant's audio.index names.
type AudioStream struct {
	Index    int    `json:"index"`
	Codec    string `json:"codec"`
	Channels int    `json:"channels"`
	// Language is the stream's language tag, omitted when absent or "und".
	Language string `json:"language,omitempty"`
	Default  bool   `json:"default"`
}

// SubtitleStream is one embedded subtitle stream; Index is ffprobe's stream
// index in the file, the number a stream grant's subs list names.
type SubtitleStream struct {
	Index int    `json:"index"`
	Codec string `json:"codec"`
	// Language is the stream's language tag, omitted when absent or "und".
	Language string `json:"language,omitempty"`
	Forced   bool   `json:"forced"`
	Default  bool   `json:"default"`
}

// Facts are the media facts ffprobe reports for one file. A zero field is
// unknown. The video fields describe the first video stream.
type Facts struct {
	// Duration is in seconds.
	Duration float64
	// Container is ffprobe's format_name, e.g. "matroska,webm".
	Container   string
	VideoCodec  string
	AudioCodecs []string
	Width       int
	Height      int
	// Bitrate is the whole file's in bits per second.
	Bitrate int64
	// VideoProfile is ffprobe's profile name, e.g. "Main 10".
	VideoProfile string
	// BitDepth is read from the pixel format.
	BitDepth int
	// VideoRange is empty when the file has no video stream.
	VideoRange VideoRange
	// FrameRate is in frames per second.
	FrameRate       float64
	AudioStreams    []AudioStream
	SubtitleStreams []SubtitleStream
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
		"-show_entries", probeEntries,
		"--", path,
	)

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w", path, err)
	}

	return parseFacts(out)
}

type ffprobeStream struct {
	Index         int    `json:"index"`
	CodecType     string `json:"codec_type"`
	CodecName     string `json:"codec_name"`
	Profile       string `json:"profile"`
	Width         int    `json:"width"`
	Height        int    `json:"height"`
	PixFmt        string `json:"pix_fmt"`
	ColorTransfer string `json:"color_transfer"`
	AvgFrameRate  string `json:"avg_frame_rate"`
	RFrameRate    string `json:"r_frame_rate"`
	Channels      int    `json:"channels"`
	Tags          struct {
		Language string `json:"language"`
	} `json:"tags"`
	Disposition struct {
		Default     int `json:"default"`
		Forced      int `json:"forced"`
		AttachedPic int `json:"attached_pic"`
	} `json:"disposition"`
	SideDataList []struct {
		SideDataType string `json:"side_data_type"`
	} `json:"side_data_list"`
}

type ffprobeOutput struct {
	Streams []ffprobeStream `json:"streams"`
	Format  struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
		BitRate    string `json:"bit_rate"`
	} `json:"format"`
}

// parseFacts decodes ffprobe json. ffprobe reports the duration and bitrate
// as strings and omits them for some containers, which leaves them 0.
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

	if decoded.Format.BitRate != "" {
		bitrate, err := strconv.ParseInt(decoded.Format.BitRate, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse ffprobe bit_rate %q: %w", decoded.Format.BitRate, err)
		}

		facts.Bitrate = bitrate
	}

	for _, stream := range decoded.Streams {
		switch {
		// VideoRange is set by the first video stream, whatever its codec,
		// that is not an attached picture (cover art): the stream a session
		// maps as 0:V:0.
		case stream.CodecType == "video" && stream.Disposition.AttachedPic == 0 && facts.VideoRange == "":
			readVideo(facts, stream)
		case stream.CodecType == "audio":
			facts.AudioCodecs = append(facts.AudioCodecs, stream.CodecName)
			facts.AudioStreams = append(facts.AudioStreams, AudioStream{
				Index:    stream.Index,
				Codec:    stream.CodecName,
				Channels: stream.Channels,
				Language: language(stream.Tags.Language),
				Default:  stream.Disposition.Default == 1,
			})
		case stream.CodecType == "subtitle":
			facts.SubtitleStreams = append(facts.SubtitleStreams, SubtitleStream{
				Index:    stream.Index,
				Codec:    stream.CodecName,
				Language: language(stream.Tags.Language),
				Forced:   stream.Disposition.Forced == 1,
				Default:  stream.Disposition.Default == 1,
			})
		}
	}

	return facts, nil
}

// readVideo fills the video facts from the file's first video stream.
func readVideo(facts *Facts, stream ffprobeStream) {
	facts.VideoCodec = stream.CodecName
	facts.Width = stream.Width
	facts.Height = stream.Height
	facts.VideoProfile = stream.Profile
	facts.BitDepth = bitDepth(stream.PixFmt)
	facts.VideoRange = videoRange(stream)

	// avg_frame_rate is 0/0 for some streams; r_frame_rate is the timebase
	// guess that stands in then.
	facts.FrameRate = frameRate(stream.AvgFrameRate)
	if facts.FrameRate == 0 {
		facts.FrameRate = frameRate(stream.RFrameRate)
	}
}

// videoRange classifies a video stream. Dolby Vision is told by its side
// data whatever the transfer says, since a DV profile 8 stream also carries
// an HDR10 or HLG base layer.
func videoRange(stream ffprobeStream) VideoRange {
	for _, side := range stream.SideDataList {
		if side.SideDataType == doviSideData {
			return RangeDV
		}
	}

	switch stream.ColorTransfer {
	case "smpte2084":
		return RangeHDR10
	case "arib-std-b67":
		return RangeHLG
	default:
		return RangeSDR
	}
}

// bitDepth reads the component depth from an ffmpeg pixel format name: the
// digits after the "p" of a planar format (yuv420p10le, p010le), else 8 for
// any other named format (yuv420p, nv12), and 0 for no format.
func bitDepth(pixFmt string) int {
	if pixFmt == "" {
		return 0
	}

	name := strings.TrimSuffix(strings.TrimSuffix(pixFmt, "le"), "be")
	prefix := strings.TrimRight(name, "0123456789")
	digits := name[len(prefix):]

	if digits == "" || !strings.HasSuffix(prefix, "p") {
		return 8
	}

	// p010 and p016 pad the depth to three digits.
	if len(digits) == 3 {
		digits = digits[1:]
	}

	depth, err := strconv.Atoi(digits)
	if err != nil {
		return 8
	}

	return depth
}

// frameRate evaluates ffprobe's "num/den" rate to three decimals; 0/0 or a
// malformed rate is 0.
func frameRate(rate string) float64 {
	num, den, ok := strings.Cut(rate, "/")
	if !ok {
		return 0
	}

	numerator, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0
	}

	denominator, err := strconv.ParseFloat(den, 64)
	if err != nil || denominator == 0 {
		return 0
	}

	return math.Round(numerator/denominator*1000) / 1000
}

// language drops ffmpeg's "undetermined" tag.
func language(tag string) string {
	if tag == "und" {
		return ""
	}

	return tag
}
