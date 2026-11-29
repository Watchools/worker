package transcode

import (
	"errors"
	"fmt"
	"strings"

	"github.com/watchools/worker/internal/capability"
)

// ErrNoEncoder means no encoder that passed this machine's test encode can
// produce the target codec, or the encoder named is one this package cannot
// drive.
var ErrNoEncoder = errors.New("transcode: no usable encoder")

// family is an encoder family: it decides the device setup, the upload
// filter and how keyframes are placed.
type family int

const (
	familyX264 family = iota
	familyVideoToolbox
	familyQSV
	familyVAAPI
	familyNVENC
	familyV4L2M2M
)

// hardwareOrder is the hardware preference, best first.
var hardwareOrder = []struct {
	suffix string
	family family
}{
	{suffix: "videotoolbox", family: familyVideoToolbox},
	{suffix: "qsv", family: familyQSV},
	{suffix: "vaapi", family: familyVAAPI},
	{suffix: "nvenc", family: familyNVENC},
	{suffix: "v4l2m2m", family: familyV4L2M2M},
}

const softwareH264 = "libx264"

// ChooseEncoder picks the encoder for codec from the measured capability:
// the first hardware family in hardwareOrder that passed, else libx264 for
// h264. It fails with ErrNoEncoder when none fits (hevc has no software
// encoder here) and with ErrInvalidSpec for VideoCopy.
func ChooseEncoder(codec VideoCodec, available []capability.Encoder) (capability.Encoder, error) {
	if codec != VideoH264 && codec != VideoHEVC {
		return capability.Encoder{}, fmt.Errorf("%w: %q is not an encode target", ErrInvalidSpec, codec)
	}

	names := []string{}
	for _, hw := range hardwareOrder {
		names = append(names, string(codec)+"_"+hw.suffix)
	}

	if codec == VideoH264 {
		names = append(names, softwareH264)
	}

	for _, name := range names {
		for _, encoder := range available {
			if encoder.Name == name {
				return encoder, nil
			}
		}
	}

	return capability.Encoder{}, fmt.Errorf("%w: for %s", ErrNoEncoder, codec)
}

// familyOf names the family of an ffmpeg encoder, false for one this package
// cannot drive.
func familyOf(name string) (family, bool) {
	if name == softwareH264 {
		return familyX264, true
	}

	for _, hw := range hardwareOrder {
		if strings.HasSuffix(name, "_"+hw.suffix) {
			return hw.family, true
		}
	}

	return 0, false
}
