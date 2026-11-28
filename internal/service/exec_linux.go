package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
)

// New is the systemd system service, run through runner. Its writes need
// root; without it they fail with fs.ErrPermission.
func New(runner Runner) (Service, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("service: this executable: %w", err)
	}

	if executable, err = filepath.EvalSymlinks(executable); err != nil {
		return nil, fmt.Errorf("service: this executable: %w", err)
	}

	// Root's home when sudo reset HOME; ~ in a root expands against it.
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("service: home directory: %w", err)
	}

	return newSystemd(runner, host{
		uid:         os.Getuid(),
		home:        home,
		executable:  executable,
		sudoUser:    os.Getenv("SUDO_USER"),
		userExists:  userExists,
		groupExists: groupExists,
		hasTool:     onPath,
		systemd:     hasSystemd(),
	}), nil
}

func userExists(name string) (bool, error) {
	_, err := user.Lookup(name)

	var unknown user.UnknownUserError
	if errors.As(err, &unknown) {
		return false, nil
	}

	return err == nil, err
}

func groupExists(name string) (bool, error) {
	_, err := user.LookupGroup(name)

	var unknown user.UnknownGroupError
	if errors.As(err, &unknown) {
		return false, nil
	}

	return err == nil, err
}

func onPath(name string) bool {
	_, err := exec.LookPath(name)

	return err == nil
}

// hasSystemd is the check systemd itself documents (sd_booted): the
// directory exists only on a host booted with systemd.
func hasSystemd() bool {
	info, err := os.Stat("/run/systemd/system")

	return err == nil && info.IsDir() && onPath("systemctl")
}
