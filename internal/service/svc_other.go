//go:build !windows

package service

import (
	"context"
)

// IsService reports whether a service manager started this process the way
// Windows does; launchd and systemd start the worker as a plain process, so
// it is never one here.
func IsService() (bool, error) {
	return false, nil
}

// RunAsService runs run: outside Windows there is no service manager
// protocol to speak.
func RunAsService(ctx context.Context, run func(context.Context) error) error {
	return run(ctx)
}
