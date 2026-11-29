package transcode

import (
	"errors"
	"testing"

	"github.com/watchools/worker/internal/capability"
)

func TestChooseEncoderPrefersHardwareInFamilyOrder(t *testing.T) {
	// The measured list is deliberately out of preference order.
	available := []capability.Encoder{
		{Name: "libx264", Codec: "h264"},
		{Name: "h264_v4l2m2m", Codec: "h264", HW: true},
		{Name: "h264_nvenc", Codec: "h264", HW: true},
		{Name: "h264_vaapi", Codec: "h264", HW: true},
		{Name: "h264_qsv", Codec: "h264", HW: true},
		{Name: "hevc_videotoolbox", Codec: "hevc", HW: true},
		{Name: "h264_videotoolbox", Codec: "h264", HW: true},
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

		got, err := ChooseEncoder(VideoH264, available)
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
		{Name: "h264_videotoolbox", Codec: "h264", HW: true},
		{Name: "hevc_videotoolbox", Codec: "hevc", HW: true},
		{Name: "libx264", Codec: "h264"},
	}

	got, err := ChooseEncoder(VideoHEVC, available)
	if err != nil {
		t.Fatal(err)
	}

	if got.Name != "hevc_videotoolbox" {
		t.Fatalf("chose %s, want hevc_videotoolbox", got.Name)
	}
}

func TestChooseEncoderFailsWithoutAPassingEncoder(t *testing.T) {
	cases := []struct {
		name      string
		codec     VideoCodec
		available []capability.Encoder
		want      error
	}{
		{
			name:      "hevc has no software fallback",
			codec:     VideoHEVC,
			available: []capability.Encoder{{Name: "libx264", Codec: "h264"}},
			want:      ErrNoEncoder,
		},
		{
			name:      "nothing passed a test encode",
			codec:     VideoH264,
			available: []capability.Encoder{},
			want:      ErrNoEncoder,
		},
		{
			name:      "copy is no encode",
			codec:     VideoCopy,
			available: []capability.Encoder{{Name: "libx264", Codec: "h264"}},
			want:      ErrInvalidSpec,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ChooseEncoder(tc.codec, tc.available)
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
