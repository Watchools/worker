package transcode

import (
	"errors"
	"strings"
	"testing"

	"github.com/watchools/worker/internal/scan"
)

func TestMasterPlaylistListsOneVariant(t *testing.T) {
	hdmi := uhdHDR10()
	aacSource := uhdHDR10()
	aacSource.AudioStreams[0].Codec = "aac"

	hlg := uhdHDR10()
	hlg.VideoRange = scan.RangeHLG

	sdr := uhdHDR10()
	sdr.VideoRange = scan.RangeSDR

	h264Copy := scan.Facts{
		Duration:     600,
		VideoCodec:   "h264",
		VideoProfile: "High",
		Width:        1920,
		Height:       1080,
		Bitrate:      8_000_000,
		VideoRange:   scan.RangeSDR,
		AudioStreams: []scan.AudioStream{
			{Index: 1, Codec: "eac3", Channels: 6},
		},
	}

	copyAudio := remux()
	copyAudio.Audio = AudioSpec{
		Index: 1,
		Codec: AudioCopy,
	}

	cases := []struct {
		name  string
		spec  Spec
		facts scan.Facts
		want  string
	}{
		{
			name:  "a 720p h264 transcode is SDR at its own rate",
			spec:  transcode720p(VideoH264, SegmentTS),
			facts: hdmi,
			want: `#EXT-X-STREAM-INF:BANDWIDTH=3792000,RESOLUTION=1280x720,` +
				`CODECS="avc1.640028,mp4a.40.2",VIDEO-RANGE=SDR`,
		},
		{
			name:  "an hevc transcode of HDR10 is Main10 PQ",
			spec:  transcode720p(VideoHEVC, SegmentFMP4),
			facts: hdmi,
			want: `#EXT-X-STREAM-INF:BANDWIDTH=3792000,RESOLUTION=1280x720,` +
				`CODECS="hvc1.2.4.L120.B0,mp4a.40.2",VIDEO-RANGE=PQ`,
		},
		{
			name:  "an hevc transcode of HLG is Main10 HLG",
			spec:  transcode720p(VideoHEVC, SegmentFMP4),
			facts: hlg,
			want: `#EXT-X-STREAM-INF:BANDWIDTH=3792000,RESOLUTION=1280x720,` +
				`CODECS="hvc1.2.4.L120.B0,mp4a.40.2",VIDEO-RANGE=HLG`,
		},
		{
			name:  "an hevc transcode of SDR is Main 8-bit",
			spec:  transcode720p(VideoHEVC, SegmentFMP4),
			facts: sdr,
			want: `#EXT-X-STREAM-INF:BANDWIDTH=3792000,RESOLUTION=1280x720,` +
				`CODECS="hvc1.1.6.L120.B0,mp4a.40.2",VIDEO-RANGE=SDR`,
		},
		{
			name:  "a copied HLG video keeps its range",
			spec:  remux(),
			facts: hlg,
			want: `#EXT-X-STREAM-INF:BANDWIDTH=58000000,RESOLUTION=3840x2160,` +
				`CODECS="hvc1.2.4.L153.B0,mp4a.40.2",VIDEO-RANGE=HLG`,
		},
		{
			name:  "a remux keeps the source codec, size and range",
			spec:  remux(),
			facts: hdmi,
			want: `#EXT-X-STREAM-INF:BANDWIDTH=58000000,RESOLUTION=3840x2160,` +
				`CODECS="hvc1.2.4.L153.B0,mp4a.40.2",VIDEO-RANGE=PQ`,
		},
		{
			name:  "a copied audio stream names its own codec",
			spec:  copyAudio,
			facts: h264Copy,
			want: `#EXT-X-STREAM-INF:BANDWIDTH=8000000,RESOLUTION=1920x1080,` +
				`CODECS="avc1.640028,ec-3",VIDEO-RANGE=SDR`,
		},
		{
			name: "a copied audio codec HLS has no name for leaves CODECS out",
			spec: Spec{
				Mode:    ModeRemux,
				Segment: SegmentTS,
				Video:   VideoSpec{Codec: VideoCopy},
				Audio:   AudioSpec{Index: 1, Codec: AudioCopy},
			},
			facts: hdmi,
			want:  `#EXT-X-STREAM-INF:BANDWIDTH=58000000,RESOLUTION=3840x2160,VIDEO-RANGE=PQ`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MasterPlaylist(tc.spec, tc.facts)
			want := "#EXTM3U\n#EXT-X-INDEPENDENT-SEGMENTS\n" + tc.want + "\nv.m3u8\n"

			if got != want {
				t.Fatalf("MasterPlaylist =\n%s\nwant\n%s", got, want)
			}

			if strings.Count(got, "#EXT-X-STREAM-INF") != 1 {
				t.Fatalf("want exactly one variant, got\n%s", got)
			}
		})
	}
}

func TestMasterPlaylistScalesTheWidthWithTheAspect(t *testing.T) {
	scope := uhdHDR10()
	scope.Width, scope.Height = 3840, 1608

	got := MasterPlaylist(transcode720p(VideoH264, SegmentTS), scope)
	if !strings.Contains(got, "RESOLUTION=1720x720,") {
		t.Fatalf("MasterPlaylist =\n%s\nwant RESOLUTION=1720x720", got)
	}

	small := uhdHDR10()
	small.Width, small.Height = 1280, 534

	got = MasterPlaylist(transcode720p(VideoH264, SegmentTS), small)
	if !strings.Contains(got, "RESOLUTION=1280x534,") {
		t.Fatalf("MasterPlaylist =\n%s\nwant the source size, never an upscale", got)
	}
}

func mustGrid(t *testing.T, duration float64) Timeline {
	t.Helper()

	timeline, err := GridTimeline(duration)
	if err != nil {
		t.Fatalf("GridTimeline(%v): %v", duration, err)
	}

	return timeline
}

func TestMediaPlaylistCutsTheDurationIntoSixSecondSegments(t *testing.T) {
	ts := MediaPlaylist(SegmentTS, mustGrid(t, 13.5))

	wantTS := "#EXTM3U\n" +
		"#EXT-X-VERSION:3\n" +
		"#EXT-X-TARGETDURATION:6\n" +
		"#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXTINF:6.000000,\nseg/0.ts\n" +
		"#EXTINF:6.000000,\nseg/1.ts\n" +
		"#EXTINF:1.500000,\nseg/2.ts\n" +
		"#EXT-X-ENDLIST\n"

	if ts != wantTS {
		t.Fatalf("ts playlist =\n%s\nwant\n%s", ts, wantTS)
	}

	fmp4 := MediaPlaylist(SegmentFMP4, mustGrid(t, 12))

	wantFMP4 := "#EXTM3U\n" +
		"#EXT-X-VERSION:6\n" +
		"#EXT-X-TARGETDURATION:6\n" +
		"#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXT-X-MAP:URI=\"init.mp4\"\n" +
		"#EXTINF:6.000000,\nseg/0.m4s\n" +
		"#EXTINF:6.000000,\nseg/1.m4s\n" +
		"#EXT-X-ENDLIST\n"

	if fmp4 != wantFMP4 {
		t.Fatalf("fmp4 playlist =\n%s\nwant\n%s", fmp4, wantFMP4)
	}
}

// TestARemuxPlaylistListsTheSourceKeyframeSegments is the reviewer's case: a
// 60 s file keyed every 10 s (keyint 240 at 24 fps) is six 10 s segments,
// not ten of 6 s, and the target duration covers them.
func TestARemuxPlaylistListsTheSourceKeyframeSegments(t *testing.T) {
	timeline, err := KeyframeTimeline(keyframesEvery(0, 10, 60), 60)
	if err != nil {
		t.Fatalf("KeyframeTimeline: %v", err)
	}

	want := "#EXTM3U\n" +
		"#EXT-X-VERSION:3\n" +
		"#EXT-X-TARGETDURATION:10\n" +
		"#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXTINF:10.000000,\nseg/0.ts\n" +
		"#EXTINF:10.000000,\nseg/1.ts\n" +
		"#EXTINF:10.000000,\nseg/2.ts\n" +
		"#EXTINF:10.000000,\nseg/3.ts\n" +
		"#EXTINF:10.000000,\nseg/4.ts\n" +
		"#EXTINF:10.000000,\nseg/5.ts\n" +
		"#EXT-X-ENDLIST\n"

	if got := MediaPlaylist(SegmentTS, timeline); got != want {
		t.Fatalf("remux playlist =\n%s\nwant\n%s", got, want)
	}
}

func TestKeyframeTimelineGroupsGOPsIntoSegmentsOfAboutSixSeconds(t *testing.T) {
	cases := []struct {
		name      string
		keyframes []float64
		duration  float64
		want      []float64
		lengths   []float64
	}{
		{
			name:      "2 s GOPs group in threes",
			keyframes: keyframesEvery(0, 2.002, 14),
			duration:  14,
			want:      []float64{0, 6.006, 12.012},
			lengths:   []float64{6.006, 6.006, 1.988},
		},
		{
			name:      "a 5.97 s GOP is a segment of its own",
			keyframes: []float64{0, 5.97, 11.94},
			duration:  15,
			want:      []float64{0, 5.97, 11.94},
			lengths:   []float64{5.97, 5.97, 3.06},
		},
		{
			name:      "segment 0 counts from the file's start",
			keyframes: []float64{0.083, 6.339, 12.595},
			duration:  13,
			want:      []float64{0.083, 6.339, 12.595},
			lengths:   []float64{6.339, 6.256, 0.405},
		},
		{
			name:      "unsorted, and keyframes past the end dropped",
			keyframes: []float64{12, 0, 6, 30},
			duration:  12,
			want:      []float64{0, 6},
			lengths:   []float64{6, 6},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := KeyframeTimeline(tc.keyframes, tc.duration)
			if err != nil {
				t.Fatalf("KeyframeTimeline: %v", err)
			}

			if len(got.Starts) != len(tc.want) {
				t.Fatalf("starts = %v, want %v", got.Starts, tc.want)
			}

			for n := range tc.want {
				if !near(got.Starts[n], tc.want[n]) || !near(got.Length(n), tc.lengths[n]) {
					t.Fatalf("segment %d = %v for %v, want %v for %v",
						n, got.Starts[n], got.Length(n), tc.want[n], tc.lengths[n])
				}
			}
		})
	}
}

func near(a, b float64) bool {
	return a-b < 1e-9 && b-a < 1e-9
}

func TestTimelinesRefuseABadDuration(t *testing.T) {
	for _, duration := range []float64{0, -1, MaxDuration + 1} {
		if _, err := GridTimeline(duration); !errors.Is(err, ErrUnknownFacts) {
			t.Fatalf("GridTimeline(%v) error = %v, want ErrUnknownFacts", duration, err)
		}

		if _, err := KeyframeTimeline([]float64{0}, duration); !errors.Is(err, ErrUnknownFacts) {
			t.Fatalf("KeyframeTimeline(%v) error = %v, want ErrUnknownFacts", duration, err)
		}
	}

	if _, err := GridTimeline(MaxDuration); err != nil {
		t.Fatalf("GridTimeline(48 h) = %v, want it accepted", err)
	}

	if _, err := KeyframeTimeline([]float64{}, 60); !errors.Is(err, ErrUnknownFacts) {
		t.Fatalf("KeyframeTimeline without keyframes = %v, want ErrUnknownFacts", err)
	}
}

func TestGridTimelineRoundsUp(t *testing.T) {
	cases := map[float64]int{
		0.2:    1,
		0.5:    1,
		6:      1,
		6.6:    2,
		12:     2,
		13.5:   3,
		30.006: 5,
		30.5:   6,
	}

	for duration, want := range cases {
		if got := mustGrid(t, duration).Count(); got != want {
			t.Fatalf("GridTimeline(%v).Count() = %d, want %d", duration, got, want)
		}
	}
}

func TestGridTimelineEndsAtTheLastFullSegmentBeforeATinyTail(t *testing.T) {
	timeline := mustGrid(t, 30.006)

	if timeline.Duration != 30 {
		t.Fatalf("Duration = %v, want 30", timeline.Duration)
	}

	if got := timeline.Length(timeline.Count() - 1); got != SegmentSeconds {
		t.Fatalf("last segment = %v s, want %d", got, SegmentSeconds)
	}

	if got := MediaPlaylist(SegmentTS, timeline); strings.Contains(got, "#EXTINF:0.006") {
		t.Fatalf("playlist lists the 6 ms tail:\n%s", got)
	}
}
