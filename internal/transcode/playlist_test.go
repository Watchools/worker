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
			name:  "an hevc transcode is Main 8-bit",
			spec:  transcode720p(VideoHEVC, SegmentFMP4),
			facts: hdmi,
			want: `#EXT-X-STREAM-INF:BANDWIDTH=3792000,RESOLUTION=1280x720,` +
				`CODECS="hvc1.1.6.L120.B0,mp4a.40.2",VIDEO-RANGE=SDR`,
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

func TestMediaPlaylistCutsTheDurationIntoSixSecondSegments(t *testing.T) {
	ts, err := MediaPlaylist(SegmentTS, 13.5)
	if err != nil {
		t.Fatalf("MediaPlaylist: %v", err)
	}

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

	fmp4, err := MediaPlaylist(SegmentFMP4, 12)
	if err != nil {
		t.Fatalf("MediaPlaylist: %v", err)
	}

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

func TestMediaPlaylistNeedsTheDuration(t *testing.T) {
	if _, err := MediaPlaylist(SegmentTS, 0); !errors.Is(err, ErrUnknownFacts) {
		t.Fatalf("MediaPlaylist(0) error = %v, want ErrUnknownFacts", err)
	}
}

func TestSegmentCountRoundsUp(t *testing.T) {
	cases := map[float64]int{
		0.5:  1,
		6:    1,
		6.01: 2,
		12:   2,
		13.5: 3,
	}

	for duration, want := range cases {
		if got := SegmentCount(duration); got != want {
			t.Fatalf("SegmentCount(%v) = %d, want %d", duration, got, want)
		}
	}
}
