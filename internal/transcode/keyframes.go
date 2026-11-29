package transcode

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// keyframeTimeout bounds the keyframe read of one session's Open. ffprobe
// reads every video packet header, which on a large remux on a slow disk can
// take this long; past it the session is refused rather than cut wrong.
const keyframeTimeout = 2 * time.Minute

// KeyframeReader reads the keyframe times of an item's first video stream,
// in seconds from the file's start time. input is the item opened by the
// session (off Windows it becomes the reader's fd 3, UnixInput); path is the
// verified absolute path, which only Windows passes on. The caller closes
// input.
type KeyframeReader func(ctx context.Context, input *os.File, path string) ([]float64, error)

// readKeyframes is the ffprobe KeyframeReader. It lists the packet flags of
// the first video stream that is not an attached picture, which reads
// packet headers only and decodes nothing.
func readKeyframes(ctx context.Context, input *os.File, path string) ([]float64, error) {
	command := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-protocol_whitelist", "file,pipe",
		"-select_streams", "V:0",
		"-show_entries", "packet=pts_time,flags:format=start_time",
		"-of", "csv",
		Input(runtime.GOOS, path),
	)

	if runtime.GOOS != "windows" {
		command.ExtraFiles = []*os.File{
			input,
		}
	}

	stderr := newStderrTail()
	command.Stderr = stderr

	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("ffprobe keyframes: %w", err)
	}

	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("ffprobe keyframes: %w", err)
	}

	keyframes, parseErr := parseKeyframes(stdout)

	// Drain what the parser left, so ffprobe never blocks on a full pipe.
	_, _ = io.Copy(io.Discard, stdout)

	if err := command.Wait(); err != nil {
		return nil, fmt.Errorf("ffprobe keyframes: %w%s", err, stderr.suffix())
	}

	if parseErr != nil {
		return nil, parseErr
	}

	return keyframes, nil
}

// parseKeyframes reads ffprobe's csv of packet=pts_time,flags and
// format=start_time: the pts of every packet flagged K, less the file's
// start time. A packet without a pts is skipped.
func parseKeyframes(r io.Reader) ([]float64, error) {
	scanner := bufio.NewScanner(r)
	keyframes := []float64{}
	start := 0.0

	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), ",")

		switch {
		case len(fields) == 3 && fields[0] == "packet" && strings.HasPrefix(fields[2], "K"):
			at, err := strconv.ParseFloat(fields[1], 64)
			if err != nil {
				continue
			}

			keyframes = append(keyframes, at)
		case len(fields) == 2 && fields[0] == "format":
			// N/A for a container without a start time, which starts at 0.
			if at, err := strconv.ParseFloat(fields[1], 64); err == nil {
				start = at
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read ffprobe keyframes: %w", err)
	}

	for i := range keyframes {
		keyframes[i] -= start
	}

	return keyframes, nil
}
