// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// removeShadowCopies removes what the shadow comparison kept for a service that Hermes now installs (docs/rollout/replication.md, the cutover): the kept database copies
// (<Dir>/<service>/<subject>) and the file trees (<Dir>/<service>/tree-<name>, also one whose tree has since left the manifest). Installing writes into
// the standby paths and keeps nothing here but its lock and the temporary file of a fetch, so these copies are never read again and only take the disk
// (Gitea's tree was 6.5 GB on Heracles and 6.9 GB on Prometheus, a month after the cutover). Nothing else in the directory is touched. It reports what
// it removed; a copy that cannot be removed is logged and tried again at the next run.
func (f *Fallback) removeShadowCopies(s FallbackService) (removed []string) {
	if f.Dir == "" || s.Name == "" {
		return nil
	}
	dir := filepath.Join(f.Dir, s.Name)
	var names []string
	for _, sub := range s.Subjects {
		if sub.Name != "" && !strings.ContainsAny(sub.Name, `/\`) && sub.Name != "." && sub.Name != ".." {
			names = append(names, sub.Name)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			f.logf("hermes: replica %s: reading %s for shadow copies: %v", s.Name, dir, err)
		}
		return nil
	}
	for _, e := range entries {
		n := e.Name()
		shadow := e.IsDir() && strings.HasPrefix(n, "tree-")
		if !shadow && e.Type().IsRegular() {
			for _, want := range names {
				if n == want {
					shadow = true
					break
				}
			}
		}
		if !shadow {
			continue
		}
		p := filepath.Join(dir, n)
		if err := removeAllWritable(p); err != nil {
			f.logf("hermes: replica %s: removing the shadow copy %s: %v", s.Name, p, err)
			continue
		}
		f.logf("hermes: replica %s: removed the shadow copy %s (Hermes installs this service, so the copy is no longer read)", s.Name, p)
		removed = append(removed, n)
	}
	return removed
}

// removeAllWritable removes a tree the shadow copy wrote, first making its directories writable: a copied tree keeps the owner's modes, and a read-only
// directory (0555) would make os.RemoveAll fail on its children.
func removeAllWritable(p string) error {
	if err := os.RemoveAll(p); err == nil {
		return nil
	}
	_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(q, 0o700)
		}
		return nil
	})
	return os.RemoveAll(p)
}
