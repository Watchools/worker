package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// errOutsideRoots is the one answer for a path outside every root, whether
// or not it exists, so an ack detail tells the cloud nothing about the disk.
var errOutsideRoots = errors.New("path is outside the worker's roots")

// The filesystem calls resolveInside makes for a requested path. Tests swap
// them to prove that a lexical refusal makes none.
var (
	evalSymlinks = filepath.EvalSymlinks
	statPath     = os.Stat
)

// resolveInside returns the symlink-free form of path when it is a directory
// inside one of roots (a root itself counts).
//
// The path comes from the cloud, so it is first checked lexically: cleaned,
// it must be a root or lie below one at a separator boundary, against the
// root as configured or as resolved. Only then does the filesystem see it,
// so a path outside every root (a UNC share on Windows, whose volume never
// prefixes a local root, included) opens no connection and probes nothing.
// The resolved path is checked again against the resolved roots, which
// refuses `<root>/../x`, a link inside the root that points out, and the
// sibling `<root>x`. A root that does not resolve (an unmounted volume)
// matches nothing. The error text is safe to send as an ack detail.
func resolveInside(path string, roots []string) (string, error) {
	// 1. Lexical: refuse what is outside every root before any call on it.
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path %s is not absolute", path)
	}

	configured, resolvedRoots := rootForms(roots)
	cleaned := filepath.Clean(path)

	if !insideAny(cleaned, configured) && !insideAny(cleaned, resolvedRoots) {
		return "", errOutsideRoots
	}

	// 2. Resolve the path, which must name a directory.
	resolved, err := evalSymlinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("path %s cannot be resolved", path)
	}

	if info, err := statPath(resolved); err != nil || !info.IsDir() {
		return "", fmt.Errorf("path %s is not a directory", path)
	}

	// 3. A link inside a root can still point out of it.
	if !insideAny(resolved, resolvedRoots) {
		return "", errOutsideRoots
	}

	return resolved, nil
}

// rootForms returns the cleaned and the resolved form of every root that
// resolves. Roots are the owner's own configuration, so resolving them is
// not a call on a cloud-sent path.
func rootForms(roots []string) ([]string, []string) {
	var configured, resolved []string

	for _, root := range roots {
		cleaned := filepath.Clean(root)

		target, err := filepath.EvalSymlinks(cleaned)
		if err != nil {
			continue
		}

		configured = append(configured, cleaned)
		resolved = append(resolved, target)
	}

	return configured, resolved
}

// insideAny reports whether path is one of roots or below one at a
// separator boundary. Both sides must already be clean.
func insideAny(path string, roots []string) bool {
	for _, root := range roots {
		prefix := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)
		if path == root || strings.HasPrefix(path, prefix) {
			return true
		}
	}

	return false
}
