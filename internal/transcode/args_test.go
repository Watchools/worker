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
	videotoolbox = capability.Encoder{Name: "h264_videotoolbox", Codec: "h264", HW: true}
	hevcVT       = capability.Encoder{Name: "hevc_videotoolbox", Codec: "hevc", HW: true}
	x264         = capability.Encoder{Name: "libx264", Codec: "h264"}
	vaapi        = capability.Encoder{Name: "h264_vaapi", Codec: "h264", HW: true}
	qsv          = capability.Encoder{Name: "h264_qsv", Codec: "h264", HW: true}
	nvenc        = capability.Encoder{Name: "h264_nvenc", Codec: "h264", HW: true}
	v4l2m2m      = capability.Encoder{Name: "h264_v4l2m2m", Codec: "h264", HW: true}
)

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

func mustArgs(t *testing.T, spec Spec, facts scan.Facts, encoder capability.Encoder, startSegment int) []string {
	t.Helper()

	args, err := Args(spec, facts, encoder, UnixInput, startSegment, outDir)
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

	want := []string{
		"-hide_banner", "-nostdin", "-y",
		"-protocol_whitelist", "file,pipe",
		"-i", "/dev/fd/3",
		"-map", "0:v:0",
		"-map", "0:1",
		"-c:v", "libx264",
		"-preset", "veryfast",
		"-vf", "scale=-2:720,format=yuv420p",
		"-b:v", "3600k",
		"-maxrate", "3600k",
		"-bufsize", "7200k",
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
	}

	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestArgsGoldenVideoToolbox(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), videotoolbox, 0)

	want := []string{
		"-hide_banner", "-nostdin", "-y",
		"-protocol_whitelist", "file,pipe",
		"-i", "/dev/fd/3",
		"-map", "0:v:0",
		"-map", "0:1",
		"-c:v", "h264_videotoolbox",
		"-vf", "scale=-2:720,format=yuv420p",
		"-b:v", "3600k",
		"-g", "144",
		"-keyint_min", "144",
		"-c:a", "aac", "-ac", "2", "-b:a", "192k",
		"-copyts", "-avoid_negative_ts", "disabled",
		"-f", "hls",
		"-hls_time", "6",
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_segment_type", "mpegts",
		"-hls_segment_filename", filepath.Join(outDir, "%d.ts"),
		filepath.Join(outDir, PlaylistName),
	}

	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}

	assertAbsent(t, got, "-maxrate", "-bufsize", "-force_key_frames")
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
	assertSeq(t, got, "-g", "144", "-keyint_min", "144")
	assertAbsent(t, got, "-force_key_frames")
}

func TestArgsGoldenNVENCUsesAFixedGOP(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), nvenc, 0)

	assertSeq(t, got, "-c:v", "h264_nvenc")
	assertSeq(t, got, "-vf", "scale=-2:720,format=yuv420p")
	assertSeq(t, got, "-g", "144", "-keyint_min", "144")
	assertSeq(t, got, "-b:v", "3600k", "-maxrate", "3600k")
	assertAbsent(t, got, "-force_key_frames", "-vaapi_device", "-init_hw_device")
}

func TestArgsV4L2M2MScalesToAWidthMultipleOf64(t *testing.T) {
	facts := uhdHDR10()
	facts.Width = 1920
	facts.Height = 1040

	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), facts, v4l2m2m, 0)

	// 1920 * 720 / 1040 is 1329.2, and the nearest multiple of 64 is 1344.
	assertSeq(t, got, "-vf", "scale=1344:720,format=yuv420p")
	assertSeq(t, got, "-g", "144", "-keyint_min", "144")
	assertAbsent(t, got, "-pix_fmt")
}

func TestArgsHEVCTargetIsTaggedHvc1InFMP4(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoHEVC, SegmentFMP4), uhdHDR10(), hevcVT, 0)

	assertSeq(t, got, "-c:v", "hevc_videotoolbox")
	assertSeq(t, got, "-tag:v", "hvc1")
	assertSeq(t, got, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4")
	assertSeq(t, got, "-hls_segment_filename", filepath.Join(outDir, "%d.m4s"))
}

func TestArgsRemuxCopiesVideoAndConvertsAudio(t *testing.T) {
	got := mustArgs(t, remux(), uhdHDR10(), capability.Encoder{}, 0)

	assertSeq(t, got, "-c:v", "copy")
	assertSeq(t, got, "-c:a", "aac", "-ac", "2")
	assertAbsent(t, got, "-vf", "-b:v", "-g", "-force_key_frames", "-tag:v")
}

func TestArgsRemuxOfHEVCIntoFMP4IsTaggedHvc1(t *testing.T) {
	spec := remux()
	spec.Segment = SegmentFMP4

	got := mustArgs(t, spec, uhdHDR10(), capability.Encoder{}, 0)

	assertSeq(t, got, "-c:v", "copy", "-tag:v", "hvc1")
}

func TestArgsCopiesTheChosenAudioStream(t *testing.T) {
	spec := remux()
	spec.Audio = AudioSpec{Index: 2, Codec: AudioCopy}

	got := mustArgs(t, spec, uhdHDR10(), capability.Encoder{}, 0)

	assertSeq(t, got, "-map", "0:v:0", "-map", "0:2")
	assertSeq(t, got, "-c:a", "copy")
	assertAbsent(t, got, "-ac", "-b:a")
}

func TestArgsRestartSeeksAsAnInputOption(t *testing.T) {
	got := mustArgs(t, transcode720p(VideoH264, SegmentTS), uhdHDR10(), x264, 25)

	assertBeforeInput(t, got, "-ss", "150")
	assertSeq(t, got, "-start_number", "25")
	// With -copyts the frame clock keeps the source time, so the keyframe
	// grid starts at the seek point rather than forcing every frame.
	assertSeq(t, got, "-force_key_frames", "expr:gte(t,150+n_forced*6)")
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

	got, err := Args(transcode720p(VideoH264, SegmentTS), uhdHDR10(), x264, input, 0, outDir)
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

	got, err := Args(transcode720p(VideoH264, SegmentTS), uhdHDR10(), x264, UnixInput, 0, dir)
	if err != nil {
		t.Fatal(err)
	}

	assertSeq(t, got, "-hls_segment_filename", filepath.Join("/tmp", "100%%", "s", "%d.ts"))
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

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := transcode720p(VideoH264, SegmentTS)
			tc.mutate(&spec)

			encoder := tc.encoder
			if encoder.Name == "" {
				encoder = x264
			}

			_, err := Args(spec, facts, encoder, UnixInput, tc.start, outDir)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestArgsRemuxRejectsAVideoEncode(t *testing.T) {
	spec := remux()
	spec.Video = VideoSpec{Codec: VideoH264, Height: 720, Kbps: 3600}

	if _, err := Args(spec, uhdHDR10(), x264, UnixInput, 0, outDir); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("err = %v, want ErrInvalidSpec", err)
	}
}

func TestArgsFixedGOPNeedsAKnownFrameRate(t *testing.T) {
	facts := uhdHDR10()
	facts.FrameRate = 0

	_, err := Args(transcode720p(VideoH264, SegmentTS), facts, nvenc, UnixInput, 0, outDir)
	if !errors.Is(err, ErrUnknownFacts) {
		t.Fatalf("err = %v, want ErrUnknownFacts", err)
	}

	// libx264 keys on time, so it does not need the frame rate.
	if _, err := Args(transcode720p(VideoH264, SegmentTS), facts, x264, UnixInput, 0, outDir); err != nil {
		t.Fatalf("libx264 without frame rate: %v", err)
	}
}

func TestSubtitleArgsExtractsOneTextStreamToWebVTT(t *testing.T) {
	outFile := filepath.Join(outDir, "sub-3.vtt")

	got, err := SubtitleArgs(uhdHDR10(), UnixInput, 3, outFile)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"-hide_banner", "-nostdin", "-y",
		"-protocol_whitelist", "file,pipe",
		"-i", "/dev/fd/3",
		"-map", "0:3",
		"-c:s", "webvtt",
		"-f", "webvtt",
		outFile,
	}

	if !slices.Equal(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestSubtitleArgsRejectsAnImageOrMissingStream(t *testing.T) {
	outFile := filepath.Join(outDir, "sub.vtt")

	for _, index := range []int{4, 1, 9} {
		if _, err := SubtitleArgs(uhdHDR10(), UnixInput, index, outFile); !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("index %d: err = %v, want ErrInvalidSpec", index, err)
		}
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
