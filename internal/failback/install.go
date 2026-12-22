// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// InstallEntry is one data entry the install swaps, every path relative to the home directory.
type InstallEntry struct {
	Path     string   `json:"path"`     // the home's data
	Staged   string   `json:"staged"`   // the staged copy
	Aside    string   `json:"aside"`    // where the home's own is set aside
	Rejected string   `json:"rejected"` // where a restore puts the installed copy
	Tree     bool     `json:"tree"`
	Excludes []string `json:"excludes,omitempty"` // a tree's: these stay the home's, moved from the set-aside tree into the installed one
	// Keep (a tree's) are excluded paths that stay set aside: the service's databases inside the tree, with their -wal, -shm and -journal, which
	// the staged databases replace.
	Keep []string `json:"keep,omitempty"`
	// Ref (a database's) is the home's own copy, whose owner and mode the installed one takes: its set-aside copy, or inside its tree's.
	Ref string `json:"ref,omitempty"`
}

// InstallSpec is a group's install, in order: each service's trees before its databases (a database inside a tree goes into the installed
// tree). A restore goes the other way.
type InstallSpec struct {
	Group   string         `json:"group"`
	Entries []InstallEntry `json:"entries"`
}

// installing is the suffix of an entry's marker, next to its set-aside copy: written before an install touches anything, removed by a restore
// once it has put the home's back, so that a restore undoes only an install that began, once.
const installing = ".installing"

// sidecars are SQLite's files next to a database: a database is moved with them, and installed without them.
var sidecars = []string{"-wal", "-shm", "-journal"}

// InstallSpecFor is the install of a group's staged data on its home, from the manifest (named as StagedServices names it).
func InstallSpecFor(m *manifest.Manifest, group, homeDir string) (InstallSpec, error) {
	spec := InstallSpec{Group: group}
	base := filepath.Join(".hermes-failback", group)
	stage, err := filepath.Rel(homeDir, StageDir(homeDir, group))
	if err != nil {
		return spec, err
	}
	for _, id := range m.GroupServices(group) {
		data := m.Services[id].Data
		var trees, dbs []InstallEntry
		for i, d := range data {
			if d.Volume != "" || d.Path == "" || filepath.IsAbs(d.Path) || !filepath.IsLocal(d.Path) {
				return spec, fmt.Errorf("services.%s.data[%d]: a failback installs folders under the home directory only", id, i)
			}
			name := DataName(i, d)
			e := InstallEntry{Path: filepath.Clean(d.Path), Staged: filepath.Join(stage, id, name), Aside: filepath.Join(base, "old", id, name),
				Rejected: filepath.Join(base, "rejected", id, name)}
			if d.Kind == "files" {
				e.Tree, e.Excludes = true, d.Exclude
				for _, o := range data {
					if rel, ok := under(e.Path, o.Path); ok && o.Kind != "files" {
						e.Keep = append(e.Keep, rel)
						for _, s := range sidecars {
							e.Keep = append(e.Keep, rel+s)
						}
					}
				}
				trees = append(trees, e)
				continue
			}
			e.Ref = e.Aside
			for j, o := range data {
				if rel, ok := under(filepath.Clean(o.Path), e.Path); ok && o.Kind == "files" {
					e.Ref = filepath.Join(base, "old", id, DataName(j, o), rel)
				}
			}
			dbs = append(dbs, e)
		}
		spec.Entries = append(append(spec.Entries, trees...), dbs...)
	}
	return spec, nil
}

// under says whether p is inside the directory dir, and where, slash-separated.
func under(dir, p string) (string, bool) {
	rel, err := filepath.Rel(dir, filepath.Clean(p))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// Installer swaps staged data into place. It runs as root, in the helper container, with the home directory as one mount, so that every
// move is a rename on one filesystem; Chown is os.Lchown unless a test sets it.
type Installer struct {
	Home  string
	Chown func(path string, uid, gid int) error
	// Owner says who owns a path, and its mode (a test gives the home's files owners it cannot create).
	Owner func(path string) (uid, gid int, mode fs.FileMode, err error)
}

func (in *Installer) owner(p string) (int, int, fs.FileMode, error) {
	if in.Owner != nil {
		return in.Owner(p)
	}
	st, err := os.Lstat(p)
	if err != nil {
		return 0, 0, 0, err
	}
	sys := st.Sys().(*syscall.Stat_t)
	return int(sys.Uid), int(sys.Gid), st.Mode().Perm(), nil
}

func (in *Installer) abs(rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("not a path under the home directory: %q", rel)
	}
	return filepath.Join(in.Home, rel), nil
}

func (in *Installer) chown(p string, uid, gid int) error {
	if in.Chown != nil {
		return in.Chown(p, uid, gid)
	}
	return os.Lchown(p, uid, gid)
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// move renames from to to, making to's directory; to must not exist.
func move(from, to string) error {
	if exists(to) {
		return fmt.Errorf("%s is in the way", to)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	return os.Rename(from, to)
}

type entryPaths struct{ p, s, a, r, m, ref string }

func (in *Installer) paths(e InstallEntry) (ep entryPaths, err error) {
	for _, x := range []struct {
		rel string
		dst *string
	}{{e.Path, &ep.p}, {e.Staged, &ep.s}, {e.Aside, &ep.a}, {e.Rejected, &ep.r}} {
		if *x.dst, err = in.abs(x.rel); err != nil {
			return ep, err
		}
	}
	ep.m = ep.a + installing
	if e.Ref != "" {
		ep.ref, err = in.abs(e.Ref)
	}
	return ep, err
}

// Install installs every entry. Running it again after a crash finishes it: an entry whose staged copy is gone is installed already, and only
// its excluded paths and owners are seen to again.
func (in *Installer) Install(spec InstallSpec) error {
	for _, e := range spec.Entries {
		if err := in.install(e); err != nil {
			return fmt.Errorf("installing %s: %w", e.Path, err)
		}
	}
	return nil
}

func (in *Installer) install(e InstallEntry) error {
	ep, err := in.paths(e)
	if err != nil {
		return err
	}
	if exists(ep.s) {
		// the marker first: a restore undoes only what an install began
		if err := os.MkdirAll(filepath.Dir(ep.m), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(ep.m, nil, 0o600); err != nil {
			return err
		}
		if !e.Tree {
			for _, s := range sidecars { // set aside first: a new database never meets the old one's journal
				if exists(ep.p + s) {
					if err := move(ep.p+s, ep.a+s); err != nil {
						return err
					}
				}
			}
		}
		if exists(ep.p) {
			if err := move(ep.p, ep.a); err != nil {
				return err
			}
		}
		if err := move(ep.s, ep.p); err != nil {
			return err
		}
	} else if !exists(ep.m) || !exists(ep.p) {
		return fmt.Errorf("nothing is staged and nothing is installed")
	}
	if !e.Tree {
		return in.ownLike(ep.p, ep.ref, true)
	}
	if exists(ep.a) {
		if err := moveExcluded(ep.a, ep.p, e.Excludes, e.Keep); err != nil {
			return err
		}
	}
	return in.ownTree(ep.p, ep.a, e.Excludes)
}

// moveExcluded moves what the excludes match, except keep, from one tree to the other (the home's own: queues, indexers, ssh host keys).
func moveExcluded(from, to string, excludes, keep []string) error {
	if len(excludes) == 0 {
		return nil
	}
	kept := map[string]bool{}
	for _, k := range keep {
		kept[k] = true
	}
	return filepath.WalkDir(from, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == from {
			return nil
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !replicate.Excluded(rel, excludes) || kept[rel] {
			return nil
		}
		if err := move(p, filepath.Join(to, filepath.FromSlash(rel))); err != nil {
			return err
		}
		if de.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
}

// ownLike gives p the owner (and, for a database, the mode) of ref, the home's own copy; without one, the owner of p's directory.
func (in *Installer) ownLike(p, ref string, mode bool) error {
	if ref == "" || !exists(ref) {
		ref, mode = filepath.Dir(p), false
	}
	uid, gid, m, err := in.owner(ref)
	if err != nil {
		return err
	}
	if mode {
		if err := os.Chmod(p, m); err != nil {
			return err
		}
	}
	return in.chown(p, uid, gid)
}

// ownTree gives every entry of the installed tree the owner of the same path in the set-aside tree, or of its nearest directory there (or of
// the installed tree's parent when the home had none). What was moved from the set-aside tree (the excluded paths) is the home's and keeps its.
func (in *Installer) ownTree(root, aside string, excludes []string) error {
	return filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := "."
		if p != root {
			if rel, err = filepath.Rel(root, p); err != nil {
				return err
			}
			if replicate.Excluded(filepath.ToSlash(rel), excludes) {
				if de.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		for r := rel; ; r = path.Dir(r) {
			ref := filepath.Join(aside, filepath.FromSlash(r))
			if exists(ref) {
				return in.ownLike(p, ref, false)
			}
			if r == "." {
				return in.ownLike(p, filepath.Dir(root), false)
			}
		}
	})
}

// Restore undoes an install that has not served yet: each installed entry is put at Rejected (a restore replaces an earlier one) and the
// home's own is moved back, its excluded paths with it. An entry that was not installed is left alone, except that a home's copy set aside
// by an install a crash interrupted is put back.
func (in *Installer) Restore(spec InstallSpec) error {
	var errs []error
	for i := len(spec.Entries) - 1; i >= 0; i-- {
		if err := in.restore(spec.Entries[i]); err != nil {
			errs = append(errs, fmt.Errorf("restoring %s: %w", spec.Entries[i].Path, err))
		}
	}
	return errors.Join(errs...)
}

func (in *Installer) restore(e InstallEntry) error {
	ep, err := in.paths(e)
	if err != nil {
		return err
	}
	if !exists(ep.m) {
		return nil // never began, or restored already
	}
	if err := in.restoreBegun(e, ep); err != nil {
		return err
	}
	return os.Remove(ep.m)
}

func (in *Installer) restoreBegun(e InstallEntry, ep entryPaths) error {
	if exists(ep.s) { // not swapped in
		if !exists(ep.p) && exists(ep.a) {
			if err := os.Rename(ep.a, ep.p); err != nil {
				return err
			}
		}
		if !e.Tree {
			for _, s := range sidecars {
				if exists(ep.a+s) && !exists(ep.p+s) {
					if err := os.Rename(ep.a+s, ep.p+s); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if e.Tree && exists(ep.a) && exists(ep.p) {
		if err := moveExcluded(ep.p, ep.a, e.Excludes, e.Keep); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(ep.r); err != nil {
		return err
	}
	for _, s := range sidecars {
		os.RemoveAll(ep.r + s)
	}
	if exists(ep.p) {
		if err := move(ep.p, ep.r); err != nil {
			return err
		}
	}
	if !e.Tree {
		for _, s := range sidecars {
			if exists(ep.p + s) {
				if err := move(ep.p+s, ep.r+s); err != nil {
					return err
				}
			}
		}
	}
	if exists(ep.a) {
		if err := os.Rename(ep.a, ep.p); err != nil {
			return err
		}
	}
	if !e.Tree {
		for _, s := range sidecars {
			if exists(ep.a + s) {
				if err := os.Rename(ep.a+s, ep.p+s); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Clear removes what an earlier failback set aside or rejected (the receive plan's first step: the lasting backup is the archive it takes next):
// the group's whole old and rejected folders, so that what was set aside for a service that has since left the group goes too (Gitea's 6.5 GB
// tree stayed on Atlas for two months after it moved from group a to c), and each entry's own paths, wherever the spec puts them.
func (in *Installer) Clear(spec InstallSpec) error {
	if spec.Group == "" || !filepath.IsLocal(spec.Group) || strings.ContainsRune(spec.Group, filepath.Separator) {
		return fmt.Errorf("not a group name: %q", spec.Group)
	}
	for _, dir := range []string{"old", "rejected"} {
		p, err := in.abs(filepath.Join(".hermes-failback", spec.Group, dir))
		if err != nil {
			return err
		}
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	for _, e := range spec.Entries {
		for _, rel := range []string{e.Aside, e.Rejected} {
			p, err := in.abs(rel)
			if err != nil {
				return err
			}
			for _, s := range append([]string{"", installing}, sidecars...) {
				if err := os.RemoveAll(p + s); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// InstallStep is the home's install of a group's staged data (the receive plan's last step before the services start), as root in the helper
// container. Undone by a restore.
func InstallStep(root executor.Root, bin string, m *manifest.Manifest, group, homeDir string) executor.Step {
	return executor.Step{Name: fmt.Sprintf("install group %s's staged data", group),
		Do:   func(ctx context.Context) error { return rootInstall(ctx, root, bin, m, group, homeDir, "") },
		Undo: func(ctx context.Context) error { return rootInstall(ctx, root, bin, m, group, homeDir, "--restore") }}
}

// ClearStep removes what an earlier failback of the group set aside or rejected (root-owned, so in the helper container). Nothing to undo.
func ClearStep(root executor.Root, bin string, m *manifest.Manifest, group, homeDir string) executor.Step {
	return executor.Step{Name: fmt.Sprintf("clear group %s's earlier failback", group),
		Do: func(ctx context.Context) error { return rootInstall(ctx, root, bin, m, group, homeDir, "--clear") }}
}

// rootInstall writes the group's install spec to its failback folder and has Hermes itself, binary at bin, carry it out as root in the helper
// container, with the home directory at /h.
func rootInstall(ctx context.Context, root executor.Root, bin string, m *manifest.Manifest, group, homeDir, mode string) error {
	spec, err := InstallSpecFor(m, group, homeDir)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	file := filepath.Join(homeDir, ".hermes-failback", group, "install.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(file+".tmp", b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		return err
	}
	args := "/hermes failover install-root --home /h --spec " + shQuote(filepath.Join("/h", ".hermes-failback", group, "install.json"))
	if mode != "" {
		args += " " + mode
	}
	return root.Run(ctx, []executor.Mount{{Host: homeDir, Container: "/h"}, {Host: bin, Container: "/hermes", ReadOnly: true}}, args)
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ReadInstallSpec reads the spec InstallStep wrote.
func ReadInstallSpec(p string) (InstallSpec, error) {
	var spec InstallSpec
	b, err := os.ReadFile(p)
	if err == nil {
		err = json.Unmarshal(b, &spec)
	}
	return spec, err
}
