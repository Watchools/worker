//go:build !windows

package transcode

import (
	"os"
	"os/exec"
	"syscall"
)

// startFFmpeg runs the ffmpeg on PATH with input as its fd 3 (UnixInput), in
// a process group of its own so a kill reaches everything it started
// (processAttr). Its stdout is discarded and the tail of its stderr goes into
// a failed exit's error: the LAN server writes no log line.
func startFFmpeg(args []string, input *os.File) (Process, error) {
	stderr := newStderrTail()

	command := exec.Command("ffmpeg", args...)
	command.ExtraFiles = []*os.File{
		input,
	}
	command.Stderr = stderr
	command.SysProcAttr = processAttr()

	if err := command.Start(); err != nil {
		return nil, err
	}

	pid := command.Process.Pid

	return supervise(command, func() {
		// Its children may have gone already; a kill of nothing is no error.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}, nil, stderr), nil
}
