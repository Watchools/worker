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

const (
	// headroom is how much faster than real time an encoder must run.
	headroom = 1.5
	// assumedFrameRate stands in for an unknown frame rate in the speed check.
	assumedFrameRate = 30
	// maxSpeedUp caps how much a target below 1080p speeds the measured
	// encoder up.
	maxSpeedUp = 4
)

// ChooseEncoder picks the encoder for a codec encode to height (pixels) of a
// source at frameRate (0 when unknown), from the measured capability, by the
// backend's rule so the worker never undoes its decision: an encoder counts
// only when it keeps up (fps_1080p * min(4, (1080/height)^2) is at least 1.5
// times the frame rate, 30 when unknown), and a fixed-GOP family counts only
// with a known frame rate. Of those, the first hardware family in
// hardwareOrder wins, else libx264 for h264. It fails with ErrNoEncoder when
// none qualifies (hevc has no software encoder here) and with ErrInvalidSpec
// for VideoCopy or a height that is not positive.
func ChooseEncoder(
	codec VideoCodec,
	height int,
	frameRate float64,
	available []capability.Encoder,
) (capability.Encoder, error) {
	if codec != VideoH264 && codec != VideoHEVC {
		return capability.Encoder{}, fmt.Errorf("%w: %q is not an encode target", ErrInvalidSpec, codec)
	}

	if height <= 0 {
		return capability.Encoder{}, fmt.Errorf("%w: encode to height %d", ErrInvalidSpec, height)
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
			if encoder.Name == name && usable(encoder, height, frameRate) {
				return encoder, nil
			}
		}
	}

	return capability.Encoder{}, fmt.Errorf("%w: for %s at %dp", ErrNoEncoder, codec, height)
}

// usable is the backend's keepsUp rule for one encoder.
func usable(encoder capability.Encoder, height int, frameRate float64) bool {
	fam, ok := familyOf(encoder.Name)
	if !ok {
		return false
	}

	if frameRate <= 0 {
		if fixedGOP(fam) {
			return false
		}

		frameRate = assumedFrameRate
	}

	scale := 1080 / float64(height)
	speedUp := min(maxSpeedUp, scale*scale)

	return encoder.FPS1080p*speedUp >= headroom*frameRate
}

// fixedGOP reports a family whose keyframe interval is set in frames, which
// needs the frame rate.
func fixedGOP(fam family) bool {
	switch fam {
	case familyVideoToolbox, familyQSV, familyNVENC, familyV4L2M2M:
		return true
	default:
		return false
	}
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
