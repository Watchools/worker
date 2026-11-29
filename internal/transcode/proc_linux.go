package transcode

import (
	"syscall"
)

// processAttr puts ffmpeg in its own process group and has the kernel kill
// it when the worker dies, so a crash leaves no encoder running. Pdeathsig
// fires when the starting OS thread exits, which the Go runtime does only
// for a thread a goroutine locked and left locked; the worker locks none.
func processAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}
