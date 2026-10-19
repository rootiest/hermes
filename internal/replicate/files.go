// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Entry is one thing in a tree: a regular file (with its hash), a directory or a symlink (which is recorded, never followed).
type Entry struct {
	Path   string      `json:"path"` // relative to the root, slash-separated
	Type   string      `json:"type"` // file, dir or symlink
	Size   int64       `json:"size,omitempty"`
	Mode   fs.FileMode `json:"mode"`  // the permission bits only
	MTime  int64       `json:"mtime"` // unix nanoseconds
	SHA256 string      `json:"sha256,omitempty"`
	Link   string      `json:"link,omitempty"`
}

// Manifest is a sorted list of entries. Two trees are the same tree when their manifests are equal, apart from modification times.
type Manifest struct {
	Entries []Entry  `json:"entries"`
	Skipped []string `json:"skipped,omitempty"` // sockets, devices and other things a replica cannot hold
}

// HashCache remembers the hash of a file by its path, size and modification time, so a tree is rehashed only where something changed.
type HashCache map[string]cachedHash

type cachedHash struct {
	Size  int64
	MTime int64
	SHA   string
}

// Excluded reports whether a relative path is left out by the patterns. A pattern without a glob character leaves out that path and everything under it
// (anchored at the root: "gitea/queues"). A pattern with one (`*`, `?`, `[`) is matched with path.Match against the file name, or against the whole relative
// path when the pattern contains a slash ("*.tar.gz", "gitea/*.db").
func Excluded(rel string, patterns []string) bool {
	for _, p := range patterns {
		p = strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/")
		if p == "" {
			continue
		}
		if !strings.ContainsAny(p, "*?[") {
			if rel == p || strings.HasPrefix(rel, p+"/") {
				return true
			}
			continue
		}
		target := rel
		if !strings.Contains(p, "/") {
			target = path.Base(rel)
		}
		if ok, _ := path.Match(p, target); ok {
			return true
		}
		// a glob that names a directory leaves out what is under it too
		for dir := path.Dir(rel); dir != "." && dir != "/"; dir = path.Dir(dir) {
			t := dir
			if !strings.Contains(p, "/") {
				t = path.Base(dir)
			}
			if ok, _ := path.Match(p, t); ok {
				return true
			}
		}
	}
	return false
}

// Walk lists the tree under root. Regular files are hashed (through cache when it is not nil, and the cache is updated); with hash false only sizes and
// times are recorded. Symlinks are recorded and not followed, and sockets, devices and pipes are skipped. A file that vanishes during the walk is left out.
func Walk(ctx context.Context, root string, excludes []string, hash bool, cache HashCache) (*Manifest, error) {
	root = filepath.Clean(root)
	st, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	m := &Manifest{}
	err = filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if os.IsNotExist(err) {
				return nil // gone while we walked
			}
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if Excluded(rel, excludes) {
			if de.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := de.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		e := Entry{Path: rel, Mode: info.Mode().Perm(), MTime: info.ModTime().UnixNano()}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			e.Type = "symlink"
			if e.Link, err = os.Readlink(p); err != nil {
				return err
			}
		case info.IsDir():
			e.Type = "dir"
		case info.Mode().IsRegular():
			e.Type, e.Size = "file", info.Size()
			if hash {
				c, ok := cache[rel]
				if ok && c.Size == e.Size && c.MTime == e.MTime {
					e.SHA256 = c.SHA
				} else {
					if e.SHA256, err = hashFile(p); err != nil {
						if os.IsNotExist(err) {
							return nil
						}
						return err
					}
					if cache != nil {
						cache[rel] = cachedHash{e.Size, e.MTime, e.SHA256}
					}
				}
			}
		default:
			m.Skipped = append(m.Skipped, rel)
			return nil
		}
		m.Entries = append(m.Entries, e)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(m.Entries, func(i, j int) bool { return m.Entries[i].Path < m.Entries[j].Path })
	sort.Strings(m.Skipped)
	return m, nil
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Bytes is the total size of the regular files.
func (m *Manifest) Bytes() (n int64) {
	for _, e := range m.Entries {
		n += e.Size
	}
	return n
}

// CopyPlan is what it takes to turn the tree described by have into the one described by want.
type CopyPlan struct {
	Fetch  []Entry  // files and symlinks to copy: new, or changed (type, size, hash, link or mode)
	Mkdir  []Entry  // directories to create
	Delete []string // paths that are in have and not in want, deepest first
}

// Empty says there is nothing to do.
func (p CopyPlan) Empty() bool { return len(p.Fetch) == 0 && len(p.Mkdir) == 0 && len(p.Delete) == 0 }

// Bytes is how much the fetch would transfer.
func (p CopyPlan) Bytes() (n int64) {
	for _, e := range p.Fetch {
		n += e.Size
	}
	return n
}

// same says whether two entries are the same thing. Modification times are not compared: a replica's files get their own, and what matters is what is in them.
func same(a, b Entry) bool { return sameWith(a, b, false) }

// sameWith is same, optionally leaving the permission bits out of it (for an old copy that is known not to keep them).
func sameWith(a, b Entry, ignoreMode bool) bool {
	if a.Type != b.Type || (!ignoreMode && a.Mode != b.Mode) {
		return false
	}
	switch a.Type {
	case "file":
		return a.Size == b.Size && a.SHA256 == b.SHA256
	case "symlink":
		return a.Link == b.Link
	}
	return true
}

// PlanCopy plans the copy from a replica (have) to its source (want): a second run after the plan was applied is empty. Both manifests must have been made with
// the same excludes and with hashes.
func PlanCopy(have, want *Manifest) CopyPlan { return PlanCopyWith(have, want, false) }

// PlanCopyWith is PlanCopy, optionally keeping what have holds where only the permission bits differ (a failback stages a tree whose standby copy
// does not keep them: the home's own files and modes are kept, and only what changed is fetched).
func PlanCopyWith(have, want *Manifest, ignoreMode bool) CopyPlan {
	h := make(map[string]Entry, len(have.Entries))
	for _, e := range have.Entries {
		h[e.Path] = e
	}
	var p CopyPlan
	seen := make(map[string]bool, len(want.Entries))
	for _, w := range want.Entries {
		seen[w.Path] = true
		old, ok := h[w.Path]
		switch {
		case ok && sameWith(old, w, ignoreMode):
		case w.Type == "dir":
			p.Mkdir = append(p.Mkdir, w)
		default:
			p.Fetch = append(p.Fetch, w)
		}
	}
	for _, e := range have.Entries {
		if !seen[e.Path] {
			p.Delete = append(p.Delete, e.Path)
		}
	}
	sort.Slice(p.Delete, func(i, j int) bool {
		return len(p.Delete[i]) > len(p.Delete[j]) || (len(p.Delete[i]) == len(p.Delete[j]) && p.Delete[i] < p.Delete[j])
	})
	return p
}

// TreeDiff is one difference between two trees.
type TreeDiff struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"` // missing, extra, differs or moving
	Detail string `json:"detail,omitempty"`
}

// TreeResult is the byte-level comparison of two trees.
type TreeResult struct {
	Verdict string     `json:"verdict"` // match, explained (only files that were still changing) or mismatch
	Diffs   []TreeDiff `json:"diffs,omitempty"`
}

// CompareTrees compares a replica (b) with its source or the old copy (a), byte for byte. A file whose content differs but which was modified after
// newerThan (a unix-nanosecond time, normally when the older of the two copies was made) is **moving**, not a mismatch: it changed between the two copies.
// A path that only the replica has is **gone** (explained) when the nearest directory above it that the source still has changed after newerThan: it was
// deleted since the copy.
func CompareTrees(a, b *Manifest, newerThan int64) TreeResult {
	return CompareTreesWith(a, b, newerThan, CompareOptions{})
}

// CompareOptions adjust what CompareTreesWith calls a difference.
type CompareOptions struct {
	// IgnoreMode leaves permission bits out: for an old copy made with a tool that does not preserve them (cp -r under a umask), so that a difference that is
	// understood is not a mismatch for ever. Content, type and link targets are still compared.
	IgnoreMode bool
}

// CompareTreesWith is CompareTrees with options.
func CompareTreesWith(a, b *Manifest, newerThan int64, opt CompareOptions) TreeResult {
	am := make(map[string]Entry, len(a.Entries))
	for _, e := range a.Entries {
		am[e.Path] = e
	}
	bm := make(map[string]Entry, len(b.Entries))
	for _, e := range b.Entries {
		bm[e.Path] = e
	}
	var res TreeResult
	mismatch := false
	add := func(d TreeDiff, explained bool) {
		res.Diffs = append(res.Diffs, d)
		if !explained {
			mismatch = true
		}
	}
	for _, e := range a.Entries {
		o, ok := bm[e.Path]
		switch {
		case !ok:
			add(TreeDiff{e.Path, "missing", "not in the replica"}, newerThan > 0 && e.MTime > newerThan)
		case !sameWith(e, o, opt.IgnoreMode):
			moving := newerThan > 0 && e.Type == "file" && o.Type == "file" && (e.MTime > newerThan || o.MTime > newerThan)
			kind := "differs"
			if moving {
				kind = "moving"
			}
			add(TreeDiff{e.Path, kind, describe(e, o)}, moving)
		}
	}
	for _, e := range b.Entries {
		if _, ok := am[e.Path]; !ok {
			// Only in the replica: deleted on the source since the copy, or left behind by a copy that failed to delete it. Removing an entry changes its
			// directory's modification time, so if the nearest directory the source still has above it changed after the copy, it is gone since, not stale.
			if newerThan > 0 && changedAbove(e.Path, am, newerThan) {
				add(TreeDiff{e.Path, "gone", "deleted on the source since the copy"}, true)
				continue
			}
			add(TreeDiff{e.Path, "extra", "only in the replica"}, false)
		}
	}
	sort.Slice(res.Diffs, func(i, j int) bool { return res.Diffs[i].Path < res.Diffs[j].Path })
	switch {
	case len(res.Diffs) == 0:
		res.Verdict = Match
	case mismatch:
		res.Verdict = Mismatch
	default:
		res.Verdict = Explained
	}
	return res
}

// changedAbove reports whether the nearest ancestor of p that the source (am) still has was modified after the cutoff. A path at the top of the tree has no
// ancestor in the manifest, so nothing explains it.
func changedAbove(p string, am map[string]Entry, newerThan int64) bool {
	for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if anc, ok := am[dir]; ok {
			return anc.Type == "dir" && anc.MTime > newerThan
		}
	}
	return false
}

func describe(a, b Entry) string {
	switch {
	case a.Type != b.Type:
		return fmt.Sprintf("a %s against a %s", a.Type, b.Type)
	case a.Mode != b.Mode:
		return fmt.Sprintf("mode %o against %o", a.Mode, b.Mode)
	case a.Type == "symlink":
		return fmt.Sprintf("links to %q against %q", a.Link, b.Link)
	}
	return fmt.Sprintf("%d bytes against %d, content differs", a.Size, b.Size)
}
