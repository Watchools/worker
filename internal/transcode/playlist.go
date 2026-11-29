package transcode

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/watchools/worker/internal/scan"
)

// MediaName is the variant playlist the master playlist points at.
const MediaName = "v.m3u8"

// unknownBandwidth stands in for a copied stream whose bitrate the scan did
// not record: BANDWIDTH is required, and with one variant it only seeds the
// player's first buffer estimate.
const unknownBandwidth = 20_000_000

// MasterPlaylist is the master.m3u8 of the one rendition spec writes from an
// item with facts: a single EXT-X-STREAM-INF with BANDWIDTH, RESOLUTION
// (omitted when the source size is unknown), CODECS (omitted when a stream's
// codec has no HLS name) and VIDEO-RANGE.
func MasterPlaylist(spec Spec, facts scan.Facts) string {
	attributes := []string{
		"BANDWIDTH=" + strconv.Itoa(bandwidth(spec, facts)),
	}

	if width, height := outputSize(spec.Video, facts); height > 0 {
		attributes = append(attributes, "RESOLUTION="+strconv.Itoa(width)+"x"+strconv.Itoa(height))
	}

	video, videoKnown := videoCodecs(spec.Video, facts)
	audio, audioKnown := audioCodecs(spec.Audio, facts)

	if videoKnown && audioKnown {
		attributes = append(attributes, `CODECS="`+video+","+audio+`"`)
	}

	attributes = append(attributes, "VIDEO-RANGE="+videoRange(spec.Video, facts))

	return "#EXTM3U\n" +
		"#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXT-X-STREAM-INF:" + strings.Join(attributes, ",") + "\n" +
		MediaName + "\n"
}

// MediaPlaylist is the VOD variant playlist of an item of duration seconds:
// segment n covers [n*SegmentSeconds, (n+1)*SegmentSeconds), the last one
// the remainder. It is computed rather than read from ffmpeg, so the player
// sees every segment before any exists and seeks by asking for one. It fails
// with ErrUnknownFacts when the duration is unknown.
func MediaPlaylist(segment Segment, duration float64) (string, error) {
	if duration <= 0 {
		return "", fmt.Errorf("%w: no duration", ErrUnknownFacts)
	}

	// fMP4 needs EXT-X-MAP, which needs version 6; TS needs float EXTINF (3).
	version := "3"
	if segment == SegmentFMP4 {
		version = "6"
	}

	var playlist strings.Builder

	playlist.WriteString("#EXTM3U\n")
	playlist.WriteString("#EXT-X-VERSION:" + version + "\n")
	playlist.WriteString("#EXT-X-TARGETDURATION:" + strconv.Itoa(SegmentSeconds) + "\n")
	playlist.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	playlist.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	playlist.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	if segment == SegmentFMP4 {
		playlist.WriteString(`#EXT-X-MAP:URI="` + InitName + `"` + "\n")
	}

	count := SegmentCount(duration)
	extension := segmentExtension(segment)

	for n := range count {
		length := float64(SegmentSeconds)
		if n == count-1 {
			length = duration - float64(n*SegmentSeconds)
		}

		playlist.WriteString("#EXTINF:" + strconv.FormatFloat(length, 'f', 6, 64) + ",\n")
		playlist.WriteString("seg/" + strconv.Itoa(n) + extension + "\n")
	}

	playlist.WriteString("#EXT-X-ENDLIST\n")

	return playlist.String(), nil
}

// SegmentCount is how many segments an item of duration seconds (> 0) has.
func SegmentCount(duration float64) int {
	return int(math.Ceil(duration / SegmentSeconds))
}

// segmentExtension is the file extension of a segment, as args.go names the
// files ffmpeg writes.
func segmentExtension(segment Segment) string {
	if segment == SegmentFMP4 {
		return ".m4s"
	}

	return ".ts"
}

// bandwidth is the variant's peak rate in bits per second: the target rates
// of an encode, the file's own rate for copied video.
func bandwidth(spec Spec, facts scan.Facts) int {
	audioKbps := spec.Audio.Kbps

	if spec.Video.Codec != VideoCopy {
		return (spec.Video.Kbps + audioKbps) * 1000
	}

	if facts.Bitrate > 0 {
		return int(facts.Bitrate)
	}

	return unknownBandwidth
}

// outputSize is the picture size leaving ffmpeg, as scale=-2:<height> gives
// it; 0, 0 when the source size is unknown.
func outputSize(video VideoSpec, facts scan.Facts) (int, int) {
	if facts.Width <= 0 || facts.Height <= 0 {
		return 0, 0
	}

	if video.Codec == VideoCopy {
		return facts.Width, facts.Height
	}

	height := max(min(video.Height, facts.Height)&^1, 2)
	width := int(math.Round(float64(facts.Width)*float64(height)/float64(facts.Height)/2)) * 2

	return width, height
}

// videoCodecs is the RFC 6381 name of the video stream. An encode is always
// 8-bit 4:2:0 (args.go): High for h264, Main for hevc. Copied video is named
// from the scanned profile; the scan records no level, so it is read off the
// height.
func videoCodecs(video VideoSpec, facts scan.Facts) (string, bool) {
	codec := outputCodec(video, facts)

	_, height := outputSize(video, facts)
	if height == 0 {
		height = facts.Height
	}

	copied := video.Codec == VideoCopy
	tenBit := copied && (facts.BitDepth >= 10 || strings.Contains(facts.VideoProfile, "10"))

	switch codec {
	case string(VideoH264):
		profile := "6400"
		if copied {
			profile = h264Profile(facts.VideoProfile)
		}

		return "avc1." + profile + h264Level(height), true
	case string(VideoHEVC):
		profile := "1.6"
		if tenBit {
			profile = "2.4"
		}

		return "hvc1." + profile + ".L" + hevcLevel(height) + ".B0", true
	case "av1":
		return "av01.0." + av1Level(height) + "M." + depthDigits(tenBit), true
	case "vp9":
		profile := "00"
		if tenBit {
			profile = "02"
		}

		return "vp09." + profile + "." + vp9Level(height) + "." + depthDigits(tenBit), true
	default:
		return "", false
	}
}

// h264Profile is the profile_idc and constraint byte, in hex, of an ffprobe
// profile name; an unnamed one is taken as High, the usual film profile.
func h264Profile(name string) string {
	profiles := map[string]string{
		"Constrained Baseline":  "42E0",
		"Baseline":              "4200",
		"Main":                  "4D00",
		"Extended":              "5800",
		"High":                  "6400",
		"High 10":               "6E00",
		"High 4:2:2":            "7A00",
		"High 4:4:4 Predictive": "F400",
	}

	if profile, ok := profiles[name]; ok {
		return profile
	}

	return "6400"
}

// h264Level is level_idc in hex: 4.0 up to 1080p, else 5.1.
func h264Level(height int) string {
	if height <= 1080 {
		return "28"
	}

	return "33"
}

// hevcLevel is general_level_idc (30 times the level): 4.0 up to 1080p, else
// 5.1.
func hevcLevel(height int) string {
	if height <= 1080 {
		return "120"
	}

	return "153"
}

// av1Level is seq_level_idx: 4.0 up to 1080p, else 5.1.
func av1Level(height int) string {
	if height <= 1080 {
		return "08"
	}

	return "13"
}

// vp9Level is 10 times the level: 4.0 up to 1080p, else 5.1.
func vp9Level(height int) string {
	if height <= 1080 {
		return "40"
	}

	return "51"
}

func depthDigits(tenBit bool) string {
	if tenBit {
		return "10"
	}

	return "08"
}

// audioCodecs is the RFC 6381 name of the audio stream; false for a copied
// codec HLS has no name for (dts, truehd).
func audioCodecs(audio AudioSpec, facts scan.Facts) (string, bool) {
	if audio.Codec == AudioAAC {
		return "mp4a.40.2", true
	}

	source := ""

	for _, stream := range facts.AudioStreams {
		if stream.Index == audio.Index {
			source = stream.Codec
		}
	}

	names := map[string]string{
		"aac":  "mp4a.40.2",
		"mp3":  "mp4a.40.34",
		"ac3":  "ac-3",
		"eac3": "ec-3",
		"flac": "fLaC",
		"opus": "Opus",
		"alac": "alac",
	}

	name, ok := names[source]

	return name, ok
}

// videoRange is the VIDEO-RANGE value: an encode is SDR (no tone mapping
// yet), copied video keeps the source's transfer.
func videoRange(video VideoSpec, facts scan.Facts) string {
	if video.Codec != VideoCopy {
		return "SDR"
	}

	switch facts.VideoRange {
	case scan.RangeHDR10, scan.RangeDV:
		return "PQ"
	case scan.RangeHLG:
		return "HLG"
	default:
		return "SDR"
	}
}
