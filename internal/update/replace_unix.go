//go:build !windows

package update

import (
	"fmt"
	"os"
)

// replace renames staged over target in one step. A running process keeps
// executing the old inode, and a failed rename leaves target as it was.
func replace(staged string, target string) error {
	if err := os.Rename(staged, target); err != nil {
		return fmt.Errorf("update: install %s: %w", target, err)
	}

	return nil
}
