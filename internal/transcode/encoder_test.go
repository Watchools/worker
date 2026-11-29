package transcode

import (
	"errors"
	"testing"

	"github.com/watchools/worker/internal/capability"
)

func TestChooseEncoderPrefersHardwareInFamilyOrder(t *testing.T) {
	// The measured list is deliberately out of preference order.
	available := []capability.Encoder{
		{Name: "libx264", Codec: "h264", FPS1080p: 300},
		{Name: "h264_v4l2m2m", Codec: "h264", HW: true, FPS1080p: 300},
		{Name: "h264_nvenc", Codec: "h264", HW: true, FPS1080p: 300},
		{Name: "h264_vaapi", Codec: "h264", HW: true, FPS1080p: 300},
		{Name: "h264_qsv", Codec: "h264", HW: true, FPS1080p: 300},
		{Name: "hevc_videotoolbox", Codec: "hevc", HW: true, FPS1080p: 300},
		{Name: "h264_videotoolbox", Codec: "h264", HW: true, FPS1080p: 300},
	}

	cases := []struct {
		drop string
		want string
	}{
		{drop: "", want: "h264_videotoolbox"},
		{drop: "h264_videotoolbox", want: "h264_qsv"},
		{drop: "h264_qsv", want: "h264_vaapi"},
		{drop: "h264_vaapi", want: "h264_nvenc"},
		{drop: "h264_nvenc", want: "h264_v4l2m2m"},
		{drop: "h264_v4l2m2m", want: "libx264"},
	}

	for _, tc := range cases {
		available = without(available, tc.drop)

		got, err := ChooseEncoder(VideoH264, 1080, 23.976, available)
		if err != nil {
			t.Fatalf("after dropping %q: %v", tc.drop, err)
		}

		if got.Name != tc.want {
			t.Fatalf("after dropping %q: chose %s, want %s", tc.drop, got.Name, tc.want)
		}
	}
}

func TestChooseEncoderMatchesTheTargetCodec(t *testing.T) {
	available := []capability.Encoder{
		{Name: "h264_videotoolbox", Codec: "h264", HW: true, FPS1080p: 300},
		{Name: "hevc_videotoolbox", Codec: "hevc", HW: true, FPS1080p: 300},
		{Name: "libx264", Codec: "h264", FPS1080p: 300},
	}

	got, err := ChooseEncoder(VideoHEVC, 1080, 23.976, available)
	if err != nil {
		t.Fatal(err)
	}

	if got.Name != "hevc_videotoolbox" {
		t.Fatalf("chose %s, want hevc_videotoolbox", got.Name)
	}
}

// TestChooseEncoderAgreesWithTheBackend holds the backend's keepsUp rule:
// fps_1080p * min(4, (1080/h)^2) >= 1.5 * (frame rate, or 30 when unknown),
// and no fixed-GOP family without a known frame rate.
func TestChooseEncoderAgreesWithTheBackend(t *testing.T) {
	slowVT := capability.Encoder{Name: "h264_videotoolbox", Codec: "h264", HW: true, FPS1080p: 30}
	fastX264 := capability.Encoder{Name: "libx264", Codec: "h264", FPS1080p: 120}
	fastVT := capability.Encoder{Name: "h264_videotoolbox", Codec: "h264", HW: true, FPS1080p: 300}
	vaapiEnc := capability.Encoder{Name: "h264_vaapi", Codec: "h264", HW: true, FPS1080p: 300}
	nvencEnc := capability.Encoder{Name: "h264_nvenc", Codec: "h264", HW: true, FPS1080p: 300}

	cases := []struct {
		name      string
		height    int
		frameRate float64
		available []capability.Encoder
		want      string
	}{
		{
			name:      "a slow hardware encoder loses to a fast libx264",
			height:    1080,
			frameRate: 23.976,
			available: []capability.Encoder{slowVT, fastX264},
			want:      "libx264",
		},
		{
			name:      "a smaller target lets the slow hardware encoder keep up",
			height:    540,
			frameRate: 23.976,
			available: []capability.Encoder{slowVT, fastX264},
			want:      "h264_videotoolbox",
		},
		{
			name:      "the speed-up of a small target is capped at 4",
			height:    270,
			frameRate: 120,
			available: []capability.Encoder{slowVT, fastX264},
			want:      "libx264",
		},
		{
			name:      "an unknown frame rate skips the fixed-GOP families",
			height:    720,
			frameRate: 0,
			available: []capability.Encoder{fastVT, nvencEnc, fastX264},
			want:      "libx264",
		},
		{
			name:      "an unknown frame rate keeps vaapi, which keys on time",
			height:    720,
			frameRate: 0,
			available: []capability.Encoder{fastVT, vaapiEnc, fastX264},
			want:      "h264_vaapi",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ChooseEncoder(VideoH264, tc.height, tc.frameRate, tc.available)
			if err != nil {
				t.Fatalf("ChooseEncoder: %v", err)
			}

			if got.Name != tc.want {
				t.Fatalf("chose %s, want %s", got.Name, tc.want)
			}
		})
	}
}

func TestChooseEncoderFailsWithoutAPassingEncoder(t *testing.T) {
	cases := []struct {
		name      string
		codec     VideoCodec
		frameRate float64
		available []capability.Encoder
		want      error
	}{
		{
			name:      "hevc has no software fallback",
			codec:     VideoHEVC,
			frameRate: 25,
			available: []capability.Encoder{{Name: "libx264", Codec: "h264", FPS1080p: 300}},
			want:      ErrNoEncoder,
		},
		{
			name:      "nothing passed a test encode",
			codec:     VideoH264,
			frameRate: 25,
			available: []capability.Encoder{},
			want:      ErrNoEncoder,
		},
		{
			name:      "no encoder keeps up",
			codec:     VideoH264,
			frameRate: 60,
			available: []capability.Encoder{{Name: "libx264", Codec: "h264", FPS1080p: 40}},
			want:      ErrNoEncoder,
		},
		{
			name:      "only a fixed-GOP encoder and no frame rate",
			codec:     VideoHEVC,
			available: []capability.Encoder{{Name: "hevc_videotoolbox", Codec: "hevc", HW: true, FPS1080p: 300}},
			want:      ErrNoEncoder,
		},
		{
			name:      "copy is no encode",
			codec:     VideoCopy,
			frameRate: 25,
			available: []capability.Encoder{{Name: "libx264", Codec: "h264", FPS1080p: 300}},
			want:      ErrInvalidSpec,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ChooseEncoder(tc.codec, 1080, tc.frameRate, tc.available)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func without(encoders []capability.Encoder, name string) []capability.Encoder {
	kept := []capability.Encoder{}

	for _, encoder := range encoders {
		if encoder.Name != name {
			kept = append(kept, encoder)
		}
	}

	return kept
}
