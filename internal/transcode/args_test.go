package transcode

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/watchools/worker/internal/capability"
	"github.com/watchools/worker/internal/scan"
)

// itemName is the item's file name; it must never reach an ffmpeg argument.
const itemName = "Some.Movie.2160p.HDR10.mkv"

var outDir = filepath.Join("/tmp", "wqa", "session-7f3a")

var (
	videotoolbox = capability.Encoder{Name: "h264_videotoolbox", Codec: "h264", HW: true, FPS1080p: 300}
	hevcVT       = capability.Encoder{Name: "hevc_videotoolbox", Codec: "hevc", HW: true, FPS1080p: 300}
	x264         = capability.Encoder{Name: "libx264", Codec: "h264", FPS1080p: 120}
	vaapi        = capability.Encoder{Name: "h264_vaapi", Codec: "h264", HW: true, FPS1080p: 300}
	qsv          = capability.Encoder{Name: "h264_qsv", Codec: "h264", HW: true, FPS1080p: 300}
	nvenc        = capability.Encoder{Name: "h264_nvenc", Codec: "h264", HW: true, FPS1080p: 300}
	v4l2m2m      = capability.Encoder{Name: "h264_v4l2m2m", Codec: "h264", HW: true, FPS1080p: 300}
)

// bt709 is the colour tagging of every SDR encode.
var bt709 = []string{
	"-color_primaries", "bt709",
	"-color_trc", "bt709",
	"-colorspace", "bt709",
}

// uhdHDR10 is a 4K HEVC HDR10 file with a lossless and a lossy audio track
// and one text and one image subtitle.
func uhdHDR10() scan.Facts {
	return scan.Facts{
		Duration:     7260.5,
		Container:    "matroska,webm",
		VideoCodec:   "hevc",
		AudioCodecs:  []string{"truehd", "ac3"},
		Width:        3840,
		Height:       2160,
		Bitrate:      58_000_000,
		VideoProfile: "Main 10",
		BitDepth:     10,
		VideoRange:   scan.RangeHDR10,
		FrameRate:    23.976,
		AudioStreams: []scan.AudioStream{
			{Index: 1, Codec: "truehd", Channels: 8, Language: "eng", Default: true},
			{Index: 2, Codec: "ac3", Channels: 6, Language: "tur"},
		},
		SubtitleStreams: []scan.SubtitleStream{
			{Index: 3, Codec: "subrip", Language: "tur"},
			{Index: 4, Codec: "hdmv_pgs_subtitle", Language: "eng"},
			{Index: 5, Codec: "ass", Language: "eng"},
		},
	}
}

func transcode720p(codec VideoCodec, segment Segment) Spec {
	return Spec{
		Mode:    ModeTranscode,
		Segment: segment,
		Video: VideoSpec{
			Codec:  codec,
			Height: 720,
			Kbps:   3600,
		},
		Audio: AudioSpec{
			Index:    1,
			Codec:    AudioAAC,
			Channels: 2,
			Kbps:     192,
		},
	}
}

func remux() Spec {
	return Spec{
		Mode:    ModeRemux,
		Segment: SegmentTS,
		Video:   VideoSpec{Codec: VideoCopy},
		Audio: AudioSpec{
			Index:    1,
			Codec:    AudioAAC,
			Channels: 2,
			Kbps:     192,
		},
	}
}

// keyframesEvery is a source keyframe every step seconds from first on, up
// to duration.
func keyframesEvery(first, step, duration float64) []float64 {
	keyframes := []float64{}

	for at := first; at < duration; at += step {
		keyframes = append(keyframes, at)
	}

	return keyframes
}

// timelineFor is the timeline a session gives spec: the grid for an encode,
// a keyframe every 10 s (keyint 240 at 24 fps) for a remux.
func timelineFor(t *testing.T, spec Spec, facts scan.Facts) Timeline {
	t.Helper()

	if spec.Mode != ModeRemux {
		timeline, err := GridTimeline(facts.Duration)
		if err != nil {
			t.Fatalf("GridTimeline: %v", err)
		}

		return timeline
	}

	timeline, err := KeyframeTimeline(keyframesEvery(0, 10, facts.Duration), facts.Duration)
	if err != nil {
		t.Fatalf("KeyframeTimeline: %v", err)
	}

	return timeline
}

func mustArgs(t *testing.T, spec Spec, facts scan.Facts, encoder capability.Encoder, startSegment int) []string {
	t.Helper()

	args, err := Args(spec, facts, encoder, timelineFor(t, spec, facts), UnixInput, startSegment, outDir)
	if err != nil {
		t.Fatalf("Args: %v", err)
	}

	for _, arg := range args {
		if strings.Contains(arg, itemName) {
			t.Fatalf("argument %q names the item file", arg)
		}
	}

	return args
}

func TestArgsGoldenLibx264(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), x264, 0)

	want := slices.Concat([]string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
		"-protocol_whitelist", "file,pipe",
		"-i", "/dev/fd/3",
		"-map", "0:V:0",
		"-map", "0:1",
		"-c:v", "libx264",
		"-preset", "veryfast",
		"-vf", "scale=-2:720,format=yuv420p",
		"-b:v", "3600k",
		"-maxrate", "3600k",
		"-bufsize", "7200k",
	}, bt709, []string{
		"-force_key_frames", "expr:gte(t,n_forced*6)",
		"-sc_threshold", "0",
		"-c:a", "aac", "-ac", "2", "-b:a", "192k",
		"-copyts", "-avoid_negative_ts", "disabled",
		"-f", "hls",
		"-hls_time", "6",
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_segment_type", "mpegts",
		"-hls_segment_filename", filepath.Join(outDir, "%d.ts"),
		filepath.Join(outDir, PlaylistName),
	})

	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestArgsGoldenVideoToolbox(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), videotoolbox, 0)

	want := slices.Concat([]string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
		"-protocol_whitelist", "file,pipe",
		"-i", "/dev/fd/3",
		"-map", "0:V:0",
		"-map", "0:1",
		"-c:v", "h264_videotoolbox",
		"-vf", "scale=-2:720,format=yuv420p",
		"-b:v", "3600k",
	}, bt709, []string{
		"-force_key_frames", "expr:gte(t,n_forced*6)",
		"-g", "144",
		"-c:a", "aac", "-ac", "2", "-b:a", "192k",
		"-copyts", "-avoid_negative_ts", "disabled",
		"-f", "hls",
		"-hls_time", "6",
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_segment_type", "mpegts",
		"-hls_segment_filename", filepath.Join(outDir, "%d.ts"),
		filepath.Join(outDir, PlaylistName),
	})

	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}

	assertAbsent(t, got, "-maxrate", "-bufsize", "-keyint_min")
}

func TestArgsGoldenVAAPIInitialisesTheDeviceAndUploads(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), vaapi, 0)

	assertBeforeInput(t, got, "-vaapi_device", "/dev/dri/renderD128")
	assertSeq(t, got, "-c:v", "h264_vaapi")
	assertSeq(t, got, "-vf", "scale=-2:720,format=nv12,hwupload")
	assertSeq(t, got, "-force_key_frames", "expr:gte(t,n_forced*6)", "-sc_threshold", "0")
	assertSeq(t, got, "-b:v", "3600k", "-maxrate", "3600k", "-bufsize", "7200k")
}

func TestArgsGoldenQSVInitialisesTheDeviceAndUploads(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), qsv, 0)

	assertBeforeInput(t, got, "-init_hw_device", "qsv=hw", "-filter_hw_device", "hw")
	assertSeq(t, got, "-c:v", "h264_qsv")
	assertSeq(t, got, "-vf", "scale=-2:720,format=nv12,hwupload=extra_hw_frames=64,format=qsv")
	assertSeq(t, got, "-force_key_frames", "expr:gte(t,n_forced*6)", "-g", "144")
	assertAbsent(t, got, "-keyint_min", "-forced-idr")
}

func TestArgsGoldenNVENCForcesIDRKeyframes(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), nvenc, 0)

	assertSeq(t, got, "-c:v", "h264_nvenc")
	assertSeq(t, got, "-vf", "scale=-2:720,format=yuv420p")
	assertSeq(t, got, "-force_key_frames", "expr:gte(t,n_forced*6)", "-forced-idr", "1", "-g", "144")
	assertSeq(t, got, "-b:v", "3600k", "-maxrate", "3600k")
	assertAbsent(t, got, "-keyint_min", "-vaapi_device", "-init_hw_device")
}

// TestArgsTheGOPBoundIsNeverBelowOneSegment holds -g at the frame count of
// one segment rounded up: a bound rounded down would key every 5.99 s and
// put an extra keyframe before every forced one.
func TestArgsTheGOPBoundIsNeverBelowOneSegment(t *testing.T) {
	facts := uhdHDR10()
	facts.FrameRate = 25.04

	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), facts, videotoolbox, 0)

	assertSeq(t, got, "-g", "151")
}

func TestArgsV4L2M2MScalesToAWidthMultipleOf64(t *testing.T) {
	facts := uhdHDR10()
	facts.Width = 1920
	facts.Height = 1040

	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), facts, v4l2m2m, 0)

	// 1920 * 720 / 1040 is 1329.2, and the nearest multiple of 64 is 1344.
	assertSeq(t, got, "-vf", "scale=1344:720,format=yuv420p")
	assertSeq(t, got, "-g", "144", "-keyint_min", "144")
	assertAbsent(t, got, "-pix_fmt", "-force_key_frames")
}

func TestArgsHEVCTargetIsTaggedHvc1InFMP4(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoHEVC, SegmentFMP4), uhdHDR10(), hevcVT, 0)

	assertSeq(t, got, "-c:v", "hevc_videotoolbox")
	assertSeq(t, got, "-tag:v", "hvc1")
	assertSeq(t, got, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4")
	assertSeq(t, got, "-hls_segment_filename", filepath.Join(outDir, "%d.m4s"))
}

func TestArgsAnHEVCEncodeOfHDRKeepsItAsMain10(t *testing.T) {
	hlg := uhdHDR10()
	hlg.VideoRange = scan.RangeHLG

	sdr := uhdHDR10()
	sdr.VideoRange = scan.RangeSDR

	cases := []struct {
		name  string
		facts scan.Facts
		want  []string
	}{
		{
			name:  "hdr10",
			facts: uhdHDR10(),
			want:  []string{"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc"},
		},
		{
			name:  "hlg",
			facts: hlg,
			want:  []string{"-color_primaries", "bt2020", "-color_trc", "arib-std-b67", "-colorspace", "bt2020nc"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mustArgs(t, transcode720p(VideoHEVC, SegmentFMP4), tc.facts, hevcVT, 0)

			assertSeq(t, got, "-c:v", "hevc_videotoolbox", "-profile:v", "main10")
			assertSeq(t, got, "-vf", "scale=-2:720,format=p010le")
			assertSeq(t, got, tc.want...)
		})
	}

	// 1. The hardware upload chains carry P010 too.
	hevcQSV := capability.Encoder{Name: "hevc_qsv", Codec: "hevc", HW: true, FPS1080p: 300}
	got := mustArgs(t, transcode720p(VideoHEVC, SegmentFMP4), uhdHDR10(), hevcQSV, 0)
	assertSeq(t, got, "-vf", "scale=-2:720,format=p010le,hwupload=extra_hw_frames=64,format=qsv")

	// 2. An SDR source and an h264 target stay 8-bit BT.709.
	got = mustArgs(t, transcode720p(VideoHEVC, SegmentFMP4), sdr, hevcVT, 0)
	assertSeq(t, got, "-vf", "scale=-2:720,format=yuv420p")
	assertSeq(t, got, bt709...)
	assertAbsent(t, got, "-profile:v")

	got = mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), videotoolbox, 0)
	assertSeq(t, got, bt709...)
	assertAbsent(t, got, "-profile:v")

	// 3. v4l2m2m has no Main10 path.
	hevcV4L2 := capability.Encoder{Name: "hevc_v4l2m2m", Codec: "hevc", HW: true, FPS1080p: 300}
	spec := transcode720p(VideoHEVC, SegmentFMP4)

	_, err := Args(spec, uhdHDR10(), hevcV4L2, timelineFor(t, spec, uhdHDR10()), UnixInput, 0, outDir)
	if !errors.Is(err, ErrNoEncoder) {
		t.Fatalf("HDR hevc on v4l2m2m = %v, want ErrNoEncoder", err)
	}
}

func TestArgsGoldenRemuxCutsOnTheSourceKeyframes(t *testing.T) {
	got := mustArgs(t, remux(), uhdHDR10(), capability.Encoder{}, 0)

	want := []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
		"-protocol_whitelist", "file,pipe",
		"-i", "/dev/fd/3",
		"-map", "0:V:0",
		"-map", "0:1",
		"-c:v", "copy",
		"-c:a", "aac", "-ac", "2", "-b:a", "192k",
		"-copyts", "-avoid_negative_ts", "disabled",
		"-f", "segment",
		"-segment_format", "mpegts",
		"-segment_format_options", "avoid_negative_ts=disabled",
		"-segment_times", strings.Join(cutsEvery(10, 726), ","),
		"-segment_time_delta", "0.001",
		"-segment_start_number", "0",
		filepath.Join(outDir, "%d.ts"),
	}

	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}

	assertAbsent(t, got, "-vf", "-b:v", "-g", "-force_key_frames", "-tag:v", "-hls_time", "-copypriorss")
}

// cutsEvery is "step", "2*step", ... up to count cuts, as ffmpeg reads them.
func cutsEvery(step, count int) []string {
	cuts := []string{}

	for n := 1; n <= count; n++ {
		cuts = append(cuts, seconds(float64(n*step)))
	}

	return cuts
}

func TestArgsRemuxRestartOpensOnItsKeyframe(t *testing.T) {
	facts := uhdHDR10()
	facts.Duration = 60

	keyframes := []float64{0.042, 2.044, 6.048, 8.05, 12.054, 13.5, 19.1, 25.3}

	timeline, err := KeyframeTimeline(keyframes, facts.Duration)
	if err != nil {
		t.Fatal(err)
	}

	got, err := Args(remux(), facts, capability.Encoder{}, timeline, UnixInput, 2, outDir)
	if err != nil {
		t.Fatal(err)
	}

	// Segments open on 0.042, 6.048, 12.054, 19.1 and 25.3: segment 2 seeks
	// to just before 12.054, keeps nothing before it, and cuts relative to it.
	assertBeforeInput(t, got, "-ss", "12.053")
	assertSeq(t, got, "-c:v", "copy", "-copypriorss", "0")
	assertSeq(t, got, "-segment_times", "7.046,13.246", "-segment_time_delta", "0.001")
	assertSeq(t, got, "-segment_start_number", "2")

	// The last segment has no cut left.
	got, err = Args(remux(), facts, capability.Encoder{}, timeline, UnixInput, 4, outDir)
	if err != nil {
		t.Fatal(err)
	}

	assertAbsent(t, got, "-segment_times")
	assertSeq(t, got, "-segment_start_number", "4")
}

func TestArgsRemuxIntoFMP4WritesTheInitAndFragments(t *testing.T) {
	spec := remux()
	spec.Segment = SegmentFMP4

	got := mustArgs(t, spec, uhdHDR10(), capability.Encoder{}, 0)

	assertSeq(t, got, "-c:v", "copy", "-tag:v", "hvc1")
	assertSeq(t, got,
		"-f", "segment",
		"-segment_format", "mp4",
		"-segment_format_options", fragmentFlags,
		"-individual_header_trailer", "0",
		"-segment_header_filename", filepath.Join(outDir, InitName),
	)
	assertSeq(t, got, filepath.Join(outDir, "%d.m4s"))
}

func TestArgsCopiesTheChosenAudioStream(t *testing.T) {
	spec := remux()
	spec.Audio = AudioSpec{Index: 2, Codec: AudioCopy}

	got := mustArgs(t, spec, uhdHDR10(), capability.Encoder{}, 0)

	assertSeq(t, got, "-map", "0:V:0", "-map", "0:2")
	assertSeq(t, got, "-c:a", "copy")
	assertAbsent(t, got, "-ac", "-b:a")
}

func TestArgsRestartSeeksAsAnInputOption(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), x264, 25)

	assertBeforeInput(t, got, "-ss", "150")
	assertSeq(t, got, "-start_number", "25")
	// With -copyts, t counts from the first encoded frame, so the grid needs
	// no seek offset; an offset would force a keyframe on every frame up to
	// it, then cut 150 s late.
	assertSeq(t, got, "-force_key_frames", "expr:gte(t,n_forced*6)")
	assertAbsent(t, got, "-copypriorss")
}

func TestArgsFromTheStartNeitherSeeksNorRenumbers(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), x264, 0)

	assertAbsent(t, got, "-ss", "-start_number")
}

func TestArgsNeverUpscales(t *testing.T) {
	facts := uhdHDR10()
	facts.Width = 1280
	facts.Height = 536

	spec := transcode720p(VideoH264, SegmentTS)
	spec.Video.Height = 1080

	got := mustArgs(t, spec, facts, x264, 0)

	assertSeq(t, got, "-vf", "scale=-2:536,format=yuv420p")
}

func TestArgsTakesTheWindowsInputPath(t *testing.T) {
	input := Input("windows", `C:\Media\Movie.mkv`)
	spec := transcode720p(VideoH264, SegmentTS)

	got, err := Args(spec, uhdHDR10(), x264, timelineFor(t, spec, uhdHDR10()), input, 0, outDir)
	if err != nil {
		t.Fatal(err)
	}

	assertSeq(t, got, "-protocol_whitelist", "file,pipe", "-i", `C:\Media\Movie.mkv`)
}

func TestInputIsTheInheritedDescriptorOffWindows(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "freebsd"} {
		if got := Input(goos, "/srv/media/"+itemName); got != UnixInput {
			t.Fatalf("Input(%s) = %q, want %q", goos, got, UnixInput)
		}
	}
}

func TestArgsEscapesAPercentInTheOutputDirectory(t *testing.T) {
	dir := filepath.Join("/tmp", "100%", "s")

	for _, spec := range []Spec{transcode720p(VideoH264, SegmentTS), remux()} {
		got, err := Args(spec, uhdHDR10(), x264, timelineFor(t, spec, uhdHDR10()), UnixInput, 0, dir)
		if err != nil {
			t.Fatal(err)
		}

		assertSeq(t, got, filepath.Join("/tmp", "100%%", "s", "%d.ts"))
	}
}

func TestArgsRejectsAnInvalidPlay(t *testing.T) {
	facts := uhdHDR10()

	cases := []struct {
		name    string
		mutate  func(*Spec)
		encoder capability.Encoder
		start   int
		want    error
	}{
		{name: "direct runs no ffmpeg", mutate: func(s *Spec) { s.Mode = ModeDirect }, want: ErrInvalidSpec},
		{name: "unknown mode", mutate: func(s *Spec) { s.Mode = "burn" }, want: ErrInvalidSpec},
		{name: "unknown segment", mutate: func(s *Spec) { s.Segment = "mp4" }, want: ErrInvalidSpec},
		{name: "unknown video codec", mutate: func(s *Spec) { s.Video.Codec = "av1" }, want: ErrInvalidSpec},
		{name: "unknown audio codec", mutate: func(s *Spec) { s.Audio.Codec = "opus" }, want: ErrInvalidSpec},
		{name: "transcode to copy", mutate: func(s *Spec) { s.Video.Codec = VideoCopy }, want: ErrInvalidSpec},
		{name: "zero height", mutate: func(s *Spec) { s.Video.Height = 0 }, want: ErrInvalidSpec},
		{name: "zero bitrate", mutate: func(s *Spec) { s.Video.Kbps = 0 }, want: ErrInvalidSpec},
		{name: "aac without channels", mutate: func(s *Spec) { s.Audio.Channels = 0 }, want: ErrInvalidSpec},
		{name: "aac over 8 channels", mutate: func(s *Spec) { s.Audio.Channels = 9 }, want: ErrInvalidSpec},
		{name: "aac without bitrate", mutate: func(s *Spec) { s.Audio.Kbps = 0 }, want: ErrInvalidSpec},
		{name: "audio index is a subtitle", mutate: func(s *Spec) { s.Audio.Index = 3 }, want: ErrInvalidSpec},
		{name: "negative segment", mutate: func(*Spec) {}, start: -1, want: ErrInvalidSpec},
		{name: "segment past the end", mutate: func(*Spec) {}, start: 1211, want: ErrInvalidSpec},
		{
			name:    "encoder for another codec",
			mutate:  func(*Spec) {},
			encoder: hevcVT,
			want:    ErrInvalidSpec,
		},
		{
			name:    "encoder this package does not know",
			mutate:  func(*Spec) {},
			encoder: capability.Encoder{Name: "h264_amf", Codec: "h264", HW: true},
			want:    ErrNoEncoder,
		},
	}

	timeline, err := GridTimeline(facts.Duration)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := transcode720p(VideoH264, SegmentTS)
			tc.mutate(&spec)

			encoder := tc.encoder
			if encoder.Name == "" {
				encoder = x264
			}

			_, err := Args(spec, facts, encoder, timeline, UnixInput, tc.start, outDir)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestArgsRemuxRejectsAVideoEncode(t *testing.T) {
	spec := remux()
	spec.Video = VideoSpec{Codec: VideoH264, Height: 720, Kbps: 3600}

	_, err := Args(spec, uhdHDR10(), x264, timelineFor(t, spec, uhdHDR10()), UnixInput, 0, outDir)
	if !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("err = %v, want ErrInvalidSpec", err)
	}
}

func TestArgsFixedGOPNeedsAKnownFrameRate(t *testing.T) {
	facts := uhdHDR10()
	facts.FrameRate = 0
	spec := transcode720p(VideoH264, SegmentTS)
	timeline := timelineFor(t, spec, facts)

	for _, encoder := range []capability.Encoder{nvenc, qsv, videotoolbox, v4l2m2m} {
		if _, err := Args(spec, facts, encoder, timeline, UnixInput, 0, outDir); !errors.Is(err, ErrUnknownFacts) {
			t.Fatalf("%s: err = %v, want ErrUnknownFacts", encoder.Name, err)
		}
	}

	// libx264 and vaapi key on time, so they do not need the frame rate.
	for _, encoder := range []capability.Encoder{x264, vaapi} {
		if _, err := Args(spec, facts, encoder, timeline, UnixInput, 0, outDir); err != nil {
			t.Fatalf("%s without frame rate: %v", encoder.Name, err)
		}
	}
}

// liveChannel is the head of a relayed 1080i MPEG-2 channel as the probe
// reads it.
func liveChannel(codec string) scan.Facts {
	return scan.Facts{
		VideoCodec: codec,
		Width:      1920,
		Height:     1080,
		FrameRate:  25,
		VideoRange: scan.RangeSDR,
	}
}

func TestLiveArgsGoldenCopy(t *testing.T) {
	got, err := LiveArgs(VideoSpec{Codec: VideoCopy}, liveChannel("h264"), capability.Encoder{}, outDir)
	if err != nil {
		t.Fatalf("LiveArgs: %v", err)
	}

	want := []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
		"-protocol_whitelist", "pipe",
		"-f", "mpegts",
		"-i", "pipe:0",
		"-map", "0:V:0",
		"-map", "0:a:0?",
		"-c:v", "copy",
		"-c:a", "aac", "-ac", "2", "-b:a", "128k",
		"-f", "hls",
		"-hls_time", "4",
		"-hls_playlist_type", "event",
		"-hls_list_size", "0",
		"-hls_segment_type", "mpegts",
		"-hls_segment_filename", filepath.Join(outDir, "%d.ts"),
		filepath.Join(outDir, PlaylistName),
	}

	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestLiveArgsEncodesToH264WithAKeyframeEverySegment(t *testing.T) {
	video := VideoSpec{
		Codec:  VideoH264,
		Height: 720,
		Kbps:   3000,
	}

	got, err := LiveArgs(video, liveChannel("mpeg2video"), videotoolbox, outDir)
	if err != nil {
		t.Fatalf("LiveArgs: %v", err)
	}

	assertSeq(t, got, "-i", "pipe:0")
	assertSeq(t, got, "-c:v", "h264_videotoolbox")
	assertSeq(t, got, "-vf", "scale=-2:720,format=yuv420p")
	assertSeq(t, got, "-force_key_frames", "expr:gte(t,n_forced*4)")
	assertSeq(t, got, "-g", "100")
	assertSeq(t, got, "-hls_time", "4")
	assertAbsent(t, got, "-copyts", "-ss")

	for _, arg := range got {
		if strings.Contains(arg, "http") || strings.Contains(arg, "://") || strings.Contains(arg, "file,") {
			t.Fatalf("argument %q lets ffmpeg open something but its stdin", arg)
		}
	}
}

func TestLiveArgsRefusesWhatABrowserCannotPlay(t *testing.T) {
	cases := map[string]struct {
		video VideoSpec
		facts scan.Facts
		want  error
	}{
		"copy of mpeg2": {
			video: VideoSpec{Codec: VideoCopy},
			facts: liveChannel("mpeg2video"),
			want:  ErrInvalidSpec,
		},
		"hevc target": {
			video: VideoSpec{Codec: VideoHEVC, Height: 720, Kbps: 3000},
			facts: liveChannel("mpeg2video"),
			want:  ErrInvalidSpec,
		},
		"no height": {
			video: VideoSpec{Codec: VideoH264, Kbps: 3000},
			facts: liveChannel("mpeg2video"),
			want:  ErrInvalidSpec,
		},
		"no video": {
			video: VideoSpec{Codec: VideoCopy},
			facts: scan.Facts{},
			want:  ErrUnknownFacts,
		},
	}

	for name, tc := range cases {
		if _, err := LiveArgs(tc.video, tc.facts, x264, outDir); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
}

func TestSubtitleArgsExtractsEveryTextStreamInOneRun(t *testing.T) {
	outputs := []SubtitleOutput{
		{Index: 3, File: filepath.Join(outDir, "sub3.part")},
		{Index: 5, File: filepath.Join(outDir, "sub5.part")},
	}

	got, err := SubtitleArgs(uhdHDR10(), UnixInput, outputs)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
		"-protocol_whitelist", "file,pipe",
		"-i", "/dev/fd/3",
		"-map", "0:3", "-c:s", "webvtt", "-f", "webvtt", outputs[0].File,
		"-map", "0:5", "-c:s", "webvtt", "-f", "webvtt", outputs[1].File,
	}

	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestSubtitleArgsRejectsAnImageOrMissingStream(t *testing.T) {
	outFile := filepath.Join(outDir, "sub.vtt")

	for _, index := range []int{4, 1, 9} {
		outputs := []SubtitleOutput{
			{Index: 3, File: outFile},
			{Index: index, File: outFile},
		}

		if _, err := SubtitleArgs(uhdHDR10(), UnixInput, outputs); !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("index %d: err = %v, want ErrInvalidSpec", index, err)
		}
	}

	if _, err := SubtitleArgs(uhdHDR10(), UnixInput, nil); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("no outputs: err = %v, want ErrInvalidSpec", err)
	}
}

func assertSeq(t *testing.T, args []string, seq ...string) {
	t.Helper()

	for i := range len(args) - len(seq) + 1 {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return
		}
	}

	t.Fatalf("argv has no %q\nargv: %q", seq, args)
}

func assertBeforeInput(t *testing.T, args []string, seq ...string) {
	t.Helper()

	input := slices.Index(args, "-i")
	if input < 0 {
		t.Fatalf("argv has no -i: %q", args)
	}

	assertSeq(t, args[:input], seq...)
}

func assertAbsent(t *testing.T, args []string, flags ...string) {
	t.Helper()

	for _, flag := range flags {
		if slices.Contains(args, flag) {
			t.Fatalf("argv has %s\nargv: %q", flag, args)
		}
	}
}
