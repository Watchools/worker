//go:build unix

package admin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// staleProbeTimeout bounds the connect that tells a crashed worker's socket
// from a running one.
const staleProbeTimeout = time.Second

// DefaultListenPath is where `run` binds without --admin: the systemd
// $RUNTIME_DIRECTORY when the service manager made one, else stateDir.
func DefaultListenPath(stateDir string) string {
	for _, dir := range filepath.SplitList(os.Getenv("RUNTIME_DIRECTORY")) {
		if dir != "" {
			return filepath.Join(dir, SocketName)
		}
	}

	return filepath.Join(stateDir, SocketName)
}

// DefaultPaths are the sockets a CLI tries, in order. An explicit flagPath is
// the only one, so a mistyped --admin fails rather than reaching the installed
// worker; without it, the Linux service's runtime and state directories, then
// the per-user state directory.
func DefaultPaths(flagPath string) []string {
	if flagPath != "" {
		return []string{flagPath}
	}

	paths := []string{
		filepath.Join("/run/watchools-worker", SocketName),
		filepath.Join("/var/lib/watchools-worker", SocketName),
	}

	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".watchools-worker", SocketName))
	}

	return paths
}

// Listen binds the admin socket at path, mode 0660 with the process group on
// Linux (the service's group may administer it) and 0600 elsewhere. A socket
// left by a crashed worker is replaced; one a running worker answers on, or a
// path that is not a socket, is an error.
func Listen(path string) (net.Listener, error) {
	if err := removeStale(path); err != nil {
		return nil, err
	}

	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("admin socket: %w", err)
	}

	if err := restrict(path); err != nil {
		_ = listener.Close()

		return nil, err
	}

	return listener, nil
}

// removeStale removes path when it is a socket nobody answers on.
func removeStale(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("admin socket: %w", err)
	}

	if info.Mode()&fs.ModeSocket == 0 {
		return fmt.Errorf("admin socket: %s exists and is not a socket", path)
	}

	conn, err := net.DialTimeout("unix", path, staleProbeTimeout)
	if err == nil {
		_ = conn.Close()

		return fmt.Errorf("admin socket: another worker answers on %s", path)
	}

	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("admin socket: %w", err)
	}

	if err := os.Remove(path); err != nil {
		return fmt.Errorf("admin socket: remove the stale %s: %w", path, err)
	}

	return nil
}

func restrict(path string) error {
	mode := fs.FileMode(0o600)

	if runtime.GOOS == "linux" {
		mode = 0o660

		// A setgid directory would hand the socket its own group.
		if err := os.Lchown(path, -1, os.Getegid()); err != nil {
			return fmt.Errorf("admin socket: %w", err)
		}
	}

	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("admin socket: %w", err)
	}

	return nil
}

func dialPath(ctx context.Context, path string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}
