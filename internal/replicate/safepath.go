// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// validRel checks that a path from another host is a clean relative path inside a tree: no empty or dot components, no "..", not absolute, no NUL, no
// backslash tricks. Everything a manifest says is checked with this before anything is written.
func validRel(p string) error {
	switch {
	case p == "" || p == ".":
		return fmt.Errorf("empty path")
	case strings.ContainsRune(p, 0) || strings.Contains(p, "\\"):
		return fmt.Errorf("path %q has a character that is not allowed", p)
	case path.IsAbs(p):
		return fmt.Errorf("path %q is absolute", p)
	case path.Clean(p) != p:
		return fmt.Errorf("path %q is not clean", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." || part == "" {
			return fmt.Errorf("path %q has a %q component", p, part)
		}
	}
	return nil
}

// safeJoin joins a valid relative path to root and makes sure that nothing on the way is a symlink: the replica may hold symlinks (they are copied as
// links), and a manifest that lists a link and then a file below it must not be able to write through that link. root itself must be a real directory.
// The last component is not followed or checked here; the caller creates or replaces it without following links.
func safeJoin(root, rel string) (string, error) {
	if err := validRel(rel); err != nil {
		return "", err
	}
	cur := root
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		if i == len(parts)-1 {
			break
		}
		fi, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			continue // created by the caller, below a parent that was checked
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return "", fmt.Errorf("%s is a symlink or not a directory: nothing is written below it", cur)
		}
	}
	return cur, nil
}
