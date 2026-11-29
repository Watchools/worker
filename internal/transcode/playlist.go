package transcode

import (
	"fmt"
	"math"
	"slices"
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

// MaxDuration bounds the items a session plays, in seconds: 48 hours. A
// longer duration is a broken probe, and its playlist would be huge.
const MaxDuration = 48 * 60 * 60

// minRemuxSegment is the shortest run of source GOPs a remux groups into one
// segment, in seconds: a little under SegmentSeconds, so a 5.97 s GOP is not
// doubled up.
const minRemuxSegment = SegmentSeconds - 0.5

// Timeline is where the segments of one item cut: segment n covers
// [Starts[n], Starts[n+1]) in seconds from the file's start, the last one up
// to Duration. An encode cuts on the SegmentSeconds grid, where it forces its
// keyframes; a remux cuts on source keyframes, the only places a copied
// stream can be cut, so its Starts are those keyframes' times.
type Timeline struct {
	Starts   []float64
	Duration float64
}

// minGridTail is the shortest remainder past the last full grid segment the
// playlist lists, in seconds. A shorter one (a 30.006 s file's 6 ms) holds a
// packet or two and no video frame, which players stall on, so the playlist
// ends at the last full segment and those milliseconds are never requested.
const minGridTail = 0.5

// GridTimeline is the SegmentSeconds grid of an item of duration seconds,
// without a remainder shorter than minGridTail. It fails with
// ErrUnknownFacts for a duration that is unknown or over MaxDuration.
func GridTimeline(duration float64) (Timeline, error) {
	if err := checkDuration(duration); err != nil {
		return Timeline{}, err
	}

	count := int(math.Ceil(duration / SegmentSeconds))

	if tail := duration - float64((count-1)*SegmentSeconds); count > 1 && tail < minGridTail {
		count--
		duration = float64(count * SegmentSeconds)
	}

	starts := make([]float64, count)

	for n := range count {
		starts[n] = float64(n * SegmentSeconds)
	}

	return Timeline{
		Starts:   starts,
		Duration: duration,
	}, nil
}

// KeyframeTimeline groups the source keyframes (seconds from the file's
// start, any order) of an item of duration seconds into segments of at
// least minRemuxSegment, each opening on a keyframe. It fails with
// ErrUnknownFacts for a bad duration or when no keyframe falls inside it.
func KeyframeTimeline(keyframes []float64, duration float64) (Timeline, error) {
	if err := checkDuration(duration); err != nil {
		return Timeline{}, err
	}

	sorted := slices.Sorted(slices.Values(keyframes))
	starts := []float64{}

	for _, at := range sorted {
		if at < 0 || at >= duration {
			continue
		}

		if len(starts) == 0 || at-starts[len(starts)-1] >= minRemuxSegment {
			starts = append(starts, at)
		}
	}

	if len(starts) == 0 {
		return Timeline{}, fmt.Errorf("%w: no keyframe inside %.3f s", ErrUnknownFacts, duration)
	}

	return Timeline{
		Starts:   starts,
		Duration: duration,
	}, nil
}

func checkDuration(duration float64) error {
	if duration <= 0 {
		return fmt.Errorf("%w: no duration", ErrUnknownFacts)
	}

	if duration > MaxDuration {
		return fmt.Errorf("%w: duration %.0f s is over %d s", ErrUnknownFacts, duration, MaxDuration)
	}

	return nil
}

// Count is the number of segments.
func (t Timeline) Count() int {
	return len(t.Starts)
}

// Length is segment n's duration in seconds. Segment 0 is counted from the
// file's start even when the first keyframe comes a little later, so the
// lengths add up to Duration.
func (t Timeline) Length(n int) float64 {
	start := t.Starts[n]
	if n == 0 {
		start = 0
	}

	end := t.Duration
	if n+1 < len(t.Starts) {
		end = t.Starts[n+1]
	}

	return end - start
}

// targetDuration is EXT-X-TARGETDURATION: the longest segment rounded up,
// which RFC 8216 requires to be at least every EXTINF.
func (t Timeline) targetDuration() int {
	longest := 0.0

	for n := range t.Starts {
		longest = max(longest, t.Length(n))
	}

	// Rounding noise in a 6.000000 s length must not make the target 7.
	return max(int(math.Ceil(longest-1e-6)), 1)
}

// MediaPlaylist is the VOD variant playlist of timeline. It is computed
// rather than read from ffmpeg, so the player sees every segment before any
// exists and seeks by asking for one.
func MediaPlaylist(segment Segment, timeline Timeline) string {
	// fMP4 needs EXT-X-MAP, which needs version 6; TS needs float EXTINF (3).
	version := "3"
	if segment == SegmentFMP4 {
		version = "6"
	}

	var playlist strings.Builder

	playlist.WriteString("#EXTM3U\n")
	playlist.WriteString("#EXT-X-VERSION:" + version + "\n")
	playlist.WriteString("#EXT-X-TARGETDURATION:" + strconv.Itoa(timeline.targetDuration()) + "\n")
	playlist.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	playlist.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	playlist.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	if segment == SegmentFMP4 {
		playlist.WriteString(`#EXT-X-MAP:URI="` + InitName + `"` + "\n")
	}

	extension := segmentExtension(segment)

	for n := range timeline.Count() {
		playlist.WriteString("#EXTINF:" + strconv.FormatFloat(timeline.Length(n), 'f', 6, 64) + ",\n")
		playlist.WriteString("seg/" + strconv.Itoa(n) + extension + "\n")
	}

	playlist.WriteString("#EXT-X-ENDLIST\n")

	return playlist.String()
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

// videoCodecs is the RFC 6381 name of the video stream. An encode is 4:2:0
// (args.go): High for h264, Main for hevc, Main10 for an hevc that keeps an
// HDR range. Copied video is named
// from the scanned profile; the scan records no level, so it is read off the
// height.
func videoCodecs(video VideoSpec, facts scan.Facts) (string, bool) {
	codec := outputCodec(video, facts)

	_, height := outputSize(video, facts)
	if height == 0 {
		height = facts.Height
	}

	copied := video.Codec == VideoCopy
	tenBit := copied && (facts.BitDepth >= 10 || strings.Contains(facts.VideoProfile, "10")) ||
		!copied && encodeRange(video, facts) != scan.RangeSDR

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

// videoRange is the VIDEO-RANGE value of the range leaving ffmpeg: copied
// video keeps the source's, an encode keeps HDR10 or HLG only as a Main10
// hevc (encodeRange) and is SDR otherwise, since there is no tone mapping.
func videoRange(video VideoSpec, facts scan.Facts) string {
	switch outputRange(video, facts) {
	case scan.RangeHDR10, scan.RangeDV:
		return "PQ"
	case scan.RangeHLG:
		return "HLG"
	default:
		return "SDR"
	}
}
