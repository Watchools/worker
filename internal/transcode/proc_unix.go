//go:build !windows

package transcode

import (
	"os"
	"os/exec"
	"syscall"
)

// startFFmpeg runs the ffmpeg on PATH with input as its fd 3 (UnixInput), in
// a process group of its own so a kill reaches everything it started. Its
// output is discarded: the LAN server writes no log line.
func startFFmpeg(args []string, input *os.File) (Process, error) {
	command := exec.Command("ffmpeg", args...)
	command.ExtraFiles = []*os.File{
		input,
	}
	command.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	if err := command.Start(); err != nil {
		return nil, err
	}

	pid := command.Process.Pid

	return supervise(command, func() {
		// Its children may have gone already; a kill of nothing is no error.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}, nil), nil
}
