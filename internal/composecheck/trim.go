// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// BackupKeep is how many copies of each file a project's .bak/ keeps (rootiest-infra docs/compose-standard.md, C5).
const BackupKeep = 10

// stampRE is a copy's name in .bak/: <file>.<YYYYMMDDHHMMSS>. The stamp sorts as text in time order.
var stampRE = regexp.MustCompile(`^(.+)\.(\d{14})$`)

// Trimmed is one copy removed from a project's .bak/ (or, in a dry run, one that would be).
type Trimmed struct {
	Project string `json:"project"` // the folder under ~/docker
	File    string `json:"file"`    // the copy's name in .bak/
}

// TrimBackups keeps the newest keep copies of each file in <project>/.bak/, for every project folder under home/docker (or only dirs, when
// given), and removes the older ones. Only regular files named <file>.<YYYYMMDDHHMMSS> are counted or removed: anything else in .bak/ (another
// name, a folder, a symlink) is left for a person, since its age cannot be read from its name. With dry it removes nothing and returns what it
// would remove. A folder that cannot be read is skipped and its error returned with the others; the rest are still trimmed.
func TrimBackups(home string, dirs []string, keep int, dry bool) ([]Trimmed, error) {
	if keep < 1 {
		return nil, fmt.Errorf("keep must be at least 1, not %d", keep)
	}
	if len(dirs) == 0 {
		root := filepath.Join(home, "docker")
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				dirs = append(dirs, filepath.Join(root, e.Name()))
			}
		}
	}
	var out []Trimmed
	var errs []error
	for _, dir := range dirs {
		bak := filepath.Join(dir, ".bak")
		entries, err := os.ReadDir(bak)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		byFile := map[string][]string{} // file -> its copies' names
		for _, e := range entries {
			m := stampRE.FindStringSubmatch(e.Name())
			if m == nil || !e.Type().IsRegular() {
				continue
			}
			byFile[m[1]] = append(byFile[m[1]], e.Name())
		}
		for _, file := range slices.Sorted(maps.Keys(byFile)) {
			copies := byFile[file]
			if len(copies) <= keep {
				continue
			}
			slices.Sort(copies) // oldest first: the stamp is the end of the name and every name of one file shares the rest
			for _, name := range copies[:len(copies)-keep] {
				if !dry {
					if err := os.Remove(filepath.Join(bak, name)); err != nil {
						errs = append(errs, err)
						continue
					}
				}
				out = append(out, Trimmed{Project: filepath.Base(dir), File: name})
			}
		}
	}
	return out, errors.Join(errs...)
}
