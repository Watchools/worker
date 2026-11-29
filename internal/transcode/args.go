// Package transcode turns a stream grant's play decision into ffmpeg runs
// that write one HLS rendition of an item.
package transcode

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/watchools/worker/internal/capability"
	"github.com/watchools/worker/internal/scan"
)

// SegmentSeconds is the HLS segment length; segment n starts at
// n*SegmentSeconds of the item.
const SegmentSeconds = 6

// PlaylistName is the playlist ffmpeg writes in the output directory. The
// session serves its own precomputed playlist, never this one.
const PlaylistName = "ffmpeg.m3u8"

// InitName is the fMP4 init segment ffmpeg writes beside the segments.
const InitName = "init.mp4"

// UnixInput is the input off Windows: the item file opened by the session
// and handed to ffmpeg as its fd 3, so ffmpeg never opens a path by name.
const UnixInput = "/dev/fd/3"

var (
	// ErrInvalidSpec means the play decision cannot be turned into a run.
	ErrInvalidSpec = errors.New("transcode: invalid play")
	// ErrUnknownFacts means the play needs a media fact the scan did not
	// record.
	ErrUnknownFacts = errors.New("transcode: media facts unknown")
)

// Mode is how the item reaches the client.
type Mode string

const (
	// ModeDirect serves the file as it is; it runs no ffmpeg.
	ModeDirect    Mode = "direct"
	ModeRemux     Mode = "remux"
	ModeTranscode Mode = "transcode"
)

// Segment is the HLS segment container.
type Segment string

const (
	SegmentTS   Segment = "ts"
	SegmentFMP4 Segment = "fmp4"
)

// VideoCodec is the output video codec; VideoCopy keeps the source stream.
type VideoCodec string

const (
	VideoCopy VideoCodec = "copy"
	VideoH264 VideoCodec = "h264"
	VideoHEVC VideoCodec = "hevc"
)

// AudioCodec is the output audio codec; AudioCopy keeps the source stream.
type AudioCodec string

const (
	AudioCopy AudioCodec = "copy"
	AudioAAC  AudioCodec = "aac"
)

// Spec is one play decision. The session maps a grant's play claim onto it;
// Args checks every field, so an unknown enum value is refused, never passed
// on.
type Spec struct {
	Mode    Mode
	Segment Segment
	Video   VideoSpec
	Audio   AudioSpec
}

// VideoSpec is the video output. Height and Kbps are 0 with VideoCopy.
type VideoSpec struct {
	Codec VideoCodec
	// Height is the target height in pixels; the source is never upscaled.
	Height int
	Kbps   int
}

// AudioSpec is the audio output. Channels and Kbps are read with AudioAAC.
type AudioSpec struct {
	// Index is ffprobe's stream index in the file (scan.AudioStream.Index).
	Index    int
	Codec    AudioCodec
	Channels int
	Kbps     int
}

// textSubtitleCodecs are the embedded subtitle codecs ffmpeg converts to
// WebVTT; image subtitles would need burn-in.
var textSubtitleCodecs = []string{
	"subrip",
	"srt",
	"ass",
	"ssa",
	"webvtt",
	"mov_text",
	"text",
}

// Input is the -i argument for the item on goos: UnixInput off Windows, else
// the absolute path the session verified, since Windows has no /dev/fd.
func Input(goos, verifiedPath string) string {
	if goos == "windows" {
		return verifiedPath
	}

	return UnixInput
}

// Args is the ffmpeg argv (no shell, no binary) that writes spec as HLS
// segments into outDir, starting at segment startSegment. encoder is read
// only for ModeTranscode and must be the one ChooseEncoder gave for
// spec.Video.Codec. It fails with ErrInvalidSpec for an invalid or direct
// play, ErrNoEncoder for an encoder it cannot drive, and ErrUnknownFacts when
// the encode needs a fact the scan lacks.
func Args(
	spec Spec,
	facts scan.Facts,
	encoder capability.Encoder,
	input string,
	startSegment int,
	outDir string,
) ([]string, error) {
	// 1. Refuse what cannot run before building anything.
	if err := spec.validate(); err != nil {
		return nil, err
	}

	if startSegment < 0 {
		return nil, fmt.Errorf("%w: start segment %d", ErrInvalidSpec, startSegment)
	}

	if facts.VideoCodec == "" {
		return nil, fmt.Errorf("%w: no video stream", ErrUnknownFacts)
	}

	if !hasAudioStream(facts, spec.Audio.Index) {
		return nil, fmt.Errorf("%w: stream %d is no audio stream", ErrInvalidSpec, spec.Audio.Index)
	}

	offset := startSegment * SegmentSeconds

	device := []string{}
	video := []string{
		"-c:v", "copy",
	}

	if spec.Mode == ModeTranscode {
		var err error

		device, video, err = encodeArgs(spec.Video, facts, encoder, offset)
		if err != nil {
			return nil, err
		}
	}

	// Apple players accept HEVC in fMP4 only under the hvc1 tag.
	if spec.Segment == SegmentFMP4 && outputCodec(spec.Video, facts) == string(VideoHEVC) {
		video = append(video, "-tag:v", "hvc1")
	}

	// 2. Input: device setup and the seek are input options.
	args := []string{
		"-hide_banner",
		"-nostdin",
		"-y",
	}
	args = append(args, device...)

	if startSegment > 0 {
		args = append(args, "-ss", strconv.Itoa(offset))
	}

	args = append(args,
		"-protocol_whitelist", "file,pipe",
		"-i", input,
		"-map", "0:v:0",
		"-map", "0:"+strconv.Itoa(spec.Audio.Index),
	)

	// 3. Streams.
	args = append(args, video...)
	args = append(args, audioArgs(spec.Audio)...)

	// 4. HLS output; -copyts keeps source time so segment n starts at n*6 s
	// after a restart, matching the precomputed playlist.
	args = append(args,
		"-copyts",
		"-avoid_negative_ts", "disabled",
	)
	args = append(args, hlsArgs(spec.Segment, startSegment, outDir)...)

	return args, nil
}

// SubtitleArgs is the ffmpeg argv that extracts the embedded text subtitle
// stream index (ffprobe's stream index) of the item to WebVTT at outFile. It
// fails with ErrInvalidSpec when index is not a text subtitle stream.
func SubtitleArgs(facts scan.Facts, input string, index int, outFile string) ([]string, error) {
	if !hasTextSubtitle(facts, index) {
		return nil, fmt.Errorf("%w: stream %d is no text subtitle", ErrInvalidSpec, index)
	}

	return []string{
		"-hide_banner",
		"-nostdin",
		"-y",
		"-protocol_whitelist", "file,pipe",
		"-i", input,
		"-map", "0:" + strconv.Itoa(index),
		"-c:s", "webvtt",
		"-f", "webvtt",
		outFile,
	}, nil
}

func (s Spec) validate() error {
	switch s.Mode {
	case ModeDirect:
		return fmt.Errorf("%w: direct play runs no ffmpeg", ErrInvalidSpec)
	case ModeRemux:
		if s.Video.Codec != VideoCopy {
			return fmt.Errorf("%w: remux with video %q", ErrInvalidSpec, s.Video.Codec)
		}
	case ModeTranscode:
		if s.Video.Codec != VideoH264 && s.Video.Codec != VideoHEVC {
			return fmt.Errorf("%w: transcode to video %q", ErrInvalidSpec, s.Video.Codec)
		}
	default:
		return fmt.Errorf("%w: mode %q", ErrInvalidSpec, s.Mode)
	}

	if s.Segment != SegmentTS && s.Segment != SegmentFMP4 {
		return fmt.Errorf("%w: segment %q", ErrInvalidSpec, s.Segment)
	}

	if err := s.Video.validate(); err != nil {
		return err
	}

	return s.Audio.validate()
}

func (v VideoSpec) validate() error {
	if v.Codec == VideoCopy {
		if v.Height != 0 || v.Kbps != 0 {
			return fmt.Errorf("%w: copied video with height %d, %d kbps", ErrInvalidSpec, v.Height, v.Kbps)
		}

		return nil
	}

	if v.Height <= 0 || v.Kbps <= 0 {
		return fmt.Errorf("%w: video height %d, %d kbps", ErrInvalidSpec, v.Height, v.Kbps)
	}

	return nil
}

func (a AudioSpec) validate() error {
	switch a.Codec {
	case AudioCopy:
		return nil
	case AudioAAC:
		if a.Channels < 1 || a.Channels > 8 || a.Kbps <= 0 {
			return fmt.Errorf("%w: aac with %d channels, %d kbps", ErrInvalidSpec, a.Channels, a.Kbps)
		}

		return nil
	default:
		return fmt.Errorf("%w: audio %q", ErrInvalidSpec, a.Codec)
	}
}

// encodeArgs gives the device options that precede the input and the video
// output options for one encode.
func encodeArgs(
	video VideoSpec,
	facts scan.Facts,
	encoder capability.Encoder,
	offset int,
) ([]string, []string, error) {
	if encoder.Codec != string(video.Codec) {
		return nil, nil, fmt.Errorf("%w: encoder %s for %s", ErrInvalidSpec, encoder.Name, video.Codec)
	}

	fam, ok := familyOf(encoder.Name)
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoEncoder, encoder.Name)
	}

	scale, err := scaleFilter(fam, video.Height, facts)
	if err != nil {
		return nil, nil, err
	}

	keyframes, err := keyframeArgs(fam, facts.FrameRate, offset)
	if err != nil {
		return nil, nil, err
	}

	device, upload := deviceSetup(fam)
	bitrate := strconv.Itoa(video.Kbps) + "k"

	args := []string{
		"-c:v", encoder.Name,
	}

	if fam == familyX264 {
		args = append(args, "-preset", "veryfast")
	}

	args = append(args,
		"-vf", scale+","+upload,
		"-b:v", bitrate,
	)

	// VideoToolbox stalls under a maxrate or bufsize cap.
	if fam != familyVideoToolbox {
		args = append(args,
			"-maxrate", bitrate,
			"-bufsize", strconv.Itoa(video.Kbps*2)+"k",
		)
	}

	return device, append(args, keyframes...), nil
}

// deviceSetup gives the hardware device options and the filter that ends the
// -vf chain. Output is 8-bit 4:2:0 for every family: there is no tone
// mapping yet, and it is the format every test-encoded encoder accepted.
func deviceSetup(fam family) ([]string, string) {
	switch fam {
	case familyVAAPI:
		return []string{
			"-vaapi_device", "/dev/dri/renderD128",
		}, "format=nv12,hwupload"
	case familyQSV:
		return []string{
			"-init_hw_device", "qsv=hw",
			"-filter_hw_device", "hw",
		}, "format=nv12,hwupload=extra_hw_frames=64,format=qsv"
	default:
		return []string{}, "format=yuv420p"
	}
}

// scaleFilter scales to the target height, never above the source, keeping
// the aspect. v4l2m2m needs a width that is a multiple of 64, so it is
// computed from the source size rather than left to scale's -2.
func scaleFilter(fam family, target int, facts scan.Facts) (string, error) {
	height := target
	if facts.Height > 0 {
		height = min(height, facts.Height)
	}

	// 4:2:0 needs even dimensions.
	height = max(height&^1, 2)

	if fam != familyV4L2M2M {
		return "scale=-2:" + strconv.Itoa(height), nil
	}

	if facts.Width <= 0 || facts.Height <= 0 {
		return "", fmt.Errorf("%w: v4l2m2m needs the source size", ErrUnknownFacts)
	}

	width := float64(facts.Width) * float64(height) / float64(facts.Height)
	width = max(math.Round(width/64)*64, 64)

	return "scale=" + strconv.Itoa(int(width)) + ":" + strconv.Itoa(height), nil
}

// keyframeArgs puts a keyframe at every segment boundary. libx264 and vaapi
// key on time; the others cannot force keyframes and take a fixed GOP of one
// segment, which needs the frame rate. offset is the seek in seconds: with
// -copyts the frame clock starts there.
func keyframeArgs(fam family, frameRate float64, offset int) ([]string, error) {
	if fam == familyX264 || fam == familyVAAPI {
		grid := "n_forced*" + strconv.Itoa(SegmentSeconds)
		if offset > 0 {
			grid = strconv.Itoa(offset) + "+" + grid
		}

		return []string{
			"-force_key_frames", "expr:gte(t," + grid + ")",
			"-sc_threshold", "0",
		}, nil
	}

	if frameRate <= 0 {
		return nil, fmt.Errorf("%w: a fixed GOP needs the frame rate", ErrUnknownFacts)
	}

	gop := strconv.Itoa(int(math.Round(frameRate * SegmentSeconds)))

	return []string{
		"-g", gop,
		"-keyint_min", gop,
	}, nil
}

func audioArgs(audio AudioSpec) []string {
	if audio.Codec == AudioCopy {
		return []string{
			"-c:a", "copy",
		}
	}

	return []string{
		"-c:a", "aac",
		"-ac", strconv.Itoa(audio.Channels),
		"-b:a", strconv.Itoa(audio.Kbps) + "k",
	}
}

func hlsArgs(segment Segment, startSegment int, outDir string) []string {
	segmentType, extension := "mpegts", "ts"
	if segment == SegmentFMP4 {
		segmentType, extension = "fmp4", "m4s"
	}

	args := []string{
		"-f", "hls",
		"-hls_time", strconv.Itoa(SegmentSeconds),
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_segment_type", segmentType,
	}

	if segment == SegmentFMP4 {
		args = append(args, "-hls_fmp4_init_filename", InitName)
	}

	if startSegment > 0 {
		args = append(args, "-start_number", strconv.Itoa(startSegment))
	}

	// The segment name is a printf template, so a % in the directory is
	// doubled to stay literal.
	pattern := filepath.Join(strings.ReplaceAll(outDir, "%", "%%"), "%d."+extension)

	return append(args,
		"-hls_segment_filename", pattern,
		filepath.Join(outDir, PlaylistName),
	)
}

// outputCodec is the codec the video stream leaves ffmpeg in.
func outputCodec(video VideoSpec, facts scan.Facts) string {
	if video.Codec == VideoCopy {
		return facts.VideoCodec
	}

	return string(video.Codec)
}

func hasAudioStream(facts scan.Facts, index int) bool {
	return slices.ContainsFunc(facts.AudioStreams, func(stream scan.AudioStream) bool {
		return stream.Index == index
	})
}

func hasTextSubtitle(facts scan.Facts, index int) bool {
	return slices.ContainsFunc(facts.SubtitleStreams, func(stream scan.SubtitleStream) bool {
		return stream.Index == index && slices.Contains(textSubtitleCodecs, stream.Codec)
	})
}
