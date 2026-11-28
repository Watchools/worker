//go:build windows

package update

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// replace swaps staged in for target. Windows refuses to overwrite a running
// executable but lets it be renamed, so target moves aside to a hidden
// target.old first; a step that fails undoes the steps before it, leaving
// target as it was. The .old file is removed by the next update, once the
// process that ran it has exited.
func replace(staged string, target string) error {
	old := target + ".old"

	// 1. A previous update's .old is no longer running.
	if err := os.Remove(old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("update: remove %s: %w", old, err)
	}

	// 2. Move the running binary aside and hide it from the install folder.
	if err := os.Rename(target, old); err != nil {
		return fmt.Errorf("update: move %s aside: %w", target, err)
	}

	attributes, err := hide(old)
	if err != nil {
		return errors.Join(
			fmt.Errorf("update: hide %s: %w", old, err),
			restore(old, target),
		)
	}

	// 3. Put the new binary in place.
	if err := os.Rename(staged, target); err != nil {
		return errors.Join(
			fmt.Errorf("update: install %s: %w", target, err),
			setAttributes(old, attributes),
			restore(old, target),
		)
	}

	return nil
}

// hide sets the hidden attribute on path and returns the attributes it had.
func hide(path string) (uint32, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}

	attributes, err := windows.GetFileAttributes(name)
	if err != nil {
		return 0, err
	}

	if err := windows.SetFileAttributes(name, attributes|windows.FILE_ATTRIBUTE_HIDDEN); err != nil {
		return 0, err
	}

	return attributes, nil
}

func setAttributes(path string, attributes uint32) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("update: unhide %s: %w", path, err)
	}

	if err := windows.SetFileAttributes(name, attributes); err != nil {
		return fmt.Errorf("update: unhide %s: %w", path, err)
	}

	return nil
}

func restore(old string, target string) error {
	if err := os.Rename(old, target); err != nil {
		return fmt.Errorf("update: restore %s: %w", target, err)
	}

	return nil
}
