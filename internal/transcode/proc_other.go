//go:build !linux && !windows

package transcode

import (
	"syscall"
)

// processAttr puts ffmpeg in its own process group. These systems have no
// parent-death signal, so a crashed worker's encoder runs until it ends.
func processAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setpgid: true,
	}
}
