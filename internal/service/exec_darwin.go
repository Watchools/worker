package service

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// New is the launchd user agent of the invoking user, run through runner.
func New(runner Runner) (Service, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("service: home directory: %w", err)
	}

	executable, err := thisExecutable()
	if err != nil {
		return nil, err
	}

	return newLaunchd(runner, host{
		uid:        os.Getuid(),
		home:       home,
		executable: executable,
		hasTool:    onAgentPath,
		writable:   writable,
	}), nil
}

func writable(dir string) bool {
	return unix.Access(dir, unix.W_OK) == nil
}

// onAgentPath looks a tool up on the agent's PATH, not this shell's: the
// agent never sees a PATH the owner set in a shell profile.
func onAgentPath(name string) bool {
	for _, dir := range filepath.SplitList(agentPath) {
		info, err := os.Stat(filepath.Join(dir, name))
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return true
		}
	}

	return false
}

// thisExecutable is the running binary with symlinks resolved, so Install
// can tell when it already runs from the installed path.
func thisExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("service: this executable: %w", err)
	}

	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", fmt.Errorf("service: this executable: %w", err)
	}

	return resolved, nil
}
