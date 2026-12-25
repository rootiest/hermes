// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

// StagedSubject is one database the home receives from the backup's lending window.
type StagedSubject struct {
	Name   string // the lent name (d<i>.db, d<i>)
	SQLite bool   // checked with quick_check once fetched; any other database is checked by its hash only
}

// StagedTree is one tree the home receives.
type StagedTree struct {
	Name     string
	Home     string   // the home's own copy (absolute), which seeds the staging copy; it may not exist
	Excludes []string // the manifest's: not lent, not staged (the install keeps the home's)
	// IgnoreMode keeps the home's file where only the permission bits differ from the backup's (a standby copy that does not keep them).
	IgnoreMode bool
}

// StagedService is what the home receives of one service.
type StagedService struct {
	Name     string
	Subjects []StagedSubject
	Trees    []StagedTree
}

// Staged says how a service was staged.
type Staged struct {
	Service                 string
	Linked, Copied, Fetched int   // files of the trees: hard links to the home's own, copies of those it may read but not link, fetched from the backup
	Bytes                   int64 // fetched, databases included
}

// Stager fetches a backup's lent copies into a staging folder on the home (docs/rollout/failover.md, M4d, E3b), with every hash checked. A tree starts as hard
// links to the home's own files (on the same filesystem; a copy where a link is not allowed, nothing where a file cannot be read), and only what
// differs from the backup's manifest is fetched, each file under a temporary name renamed into place: a hard-linked file is replaced, never written,
// so the home's own files are never touched. The staging copy is then walked again and must be the backup's manifest exactly.
type Stager struct {
	From   string // the backup's API, http://<tailnet address>:<port>
	Host   string // the backup's name in the manifest: what a request to it is signed for
	Dir    string // the staging folder: <Dir>/<service>/<name>
	Client *http.Client
	Wait   time.Duration // reading a SQLite file (default 60 s)
	Logf   func(format string, args ...any)
	// Sign signs a request to the host target as this host; nil: this host has no key and asks the backup unsigned.
	Sign func(req *http.Request, body []byte, target string) error
}

// ErrChangedWhileStaging is returned when a lent file was not what its manifest said: the backup's copy is meant to be at rest.
var ErrChangedWhileStaging = errors.New("the backup's copy changed while it was staged")

// Stage stages one service, from scratch: what an earlier attempt left in its folder is removed first (hard links and Hermes's own copies only).
func (st *Stager) Stage(ctx context.Context, s StagedService) (Staged, error) {
	out := Staged{Service: s.Name}
	dir := filepath.Join(st.Dir, s.Name)
	if err := os.RemoveAll(dir); err != nil {
		return out, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return out, err
	}
	f := &Fallback{Client: st.Client, Sign: st.Sign, Wait: st.Wait, Logf: st.Logf, api: "/v1/lend"}
	src := FallbackService{Name: s.Name, Owner: st.Host, OwnerURL: st.From}
	if len(s.Subjects) > 0 {
		var idx Index
		if _, err := f.getJSON(ctx, src, f.base(src)+"/"+url.PathEscape(s.Name), &idx, maxIndexBytes); err != nil {
			return out, fmt.Errorf("asking the backup for %s's databases: %w", s.Name, err)
		}
		byName := map[string]Snapshot{}
		for _, sn := range idx.Snapshots {
			byName[sn.Name] = sn
		}
		for _, sub := range s.Subjects {
			sn, ok := byName[sub.Name]
			if !ok {
				why := idx.Errors[sub.Name]
				if why == "" {
					why = "the backup does not lend it"
				}
				return out, fmt.Errorf("%s %s: %s", s.Name, sub.Name, why)
			}
			tmp, err := f.fetch(ctx, src, idx.Gen, sn, dir)
			if err != nil {
				return out, fmt.Errorf("fetching %s %s: %w", s.Name, sub.Name, err)
			}
			dst := filepath.Join(dir, sub.Name)
			if err := os.Rename(tmp, dst); err != nil {
				os.Remove(tmp)
				return out, err
			}
			if sub.SQLite {
				if err := quickCheck(ctx, dst, f.wait()); err != nil {
					return out, fmt.Errorf("%s %s: %w", s.Name, sub.Name, err)
				}
			}
			out.Bytes += sn.Bytes
		}
	}
	for _, t := range s.Trees {
		if err := st.tree(ctx, f, src, t, filepath.Join(dir, t.Name), &out); err != nil {
			return out, fmt.Errorf("%s %s: %w", s.Name, t.Name, err)
		}
	}
	if st.Logf != nil {
		st.Logf("hermes: staged %s: %d file(s) linked, %d copied, %d fetched (%d bytes)", s.Name, out.Linked, out.Copied, out.Fetched, out.Bytes)
	}
	return out, nil
}

func (st *Stager) tree(ctx context.Context, f *Fallback, src FallbackService, t StagedTree, dst string, out *Staged) error {
	want, err := f.fetchManifest(ctx, src, t.Name)
	if err != nil {
		return fmt.Errorf("the backup's manifest: %w", err)
	}
	modes, err := seed(ctx, t.Home, dst, t.Excludes, out)
	if err != nil {
		return fmt.Errorf("seeding from %s: %w", t.Home, err)
	}
	cache := HashCache{}
	have, err := Walk(ctx, dst, nil, true, cache)
	if err != nil {
		return err
	}
	plan := PlanCopyWith(have, want, t.IgnoreMode)
	applied := f.treeApply(ctx, src, t.Name, dst, plan)
	switch {
	case applied.Failed > 0:
		return fmt.Errorf("%d file(s) could not be fetched: %w", applied.Failed, applied.FirstError)
	case applied.Changed > 0:
		return fmt.Errorf("%w (%d file(s))", ErrChangedWhileStaging, applied.Changed)
	}
	out.Fetched += applied.Fetched
	out.Bytes += applied.Bytes
	// directories: the backup's permission bits, or the home's where they are not compared; deepest first
	var dirs []Entry
	for _, e := range want.Entries {
		if e.Type == "dir" {
			dirs = append(dirs, e)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i].Path) > len(dirs[j].Path) })
	for _, e := range dirs {
		mode := e.Mode
		if m, ok := modes[e.Path]; ok && t.IgnoreMode {
			mode = m
		}
		p, err := safeJoin(dst, e.Path)
		if err != nil {
			return err
		}
		if err := os.Chmod(p, mode); err != nil {
			return err
		}
	}
	if m, ok := modes[""]; ok {
		os.Chmod(dst, m)
	} else {
		os.Chmod(dst, 0o755)
	}
	for _, e := range plan.Fetch {
		delete(cache, e.Path)
	}
	mine, err := Walk(ctx, dst, nil, true, cache)
	if err != nil {
		return fmt.Errorf("reading the staged copy: %w", err)
	}
	return sameTree(mine, want, t.IgnoreMode)
}

// sameTree says whether a staged tree is exactly the backup's (modification times apart).
func sameTree(mine, want *Manifest, ignoreMode bool) error {
	w := make(map[string]Entry, len(want.Entries))
	for _, e := range want.Entries {
		w[e.Path] = e
	}
	for _, e := range mine.Entries {
		b, ok := w[e.Path]
		if !ok {
			return fmt.Errorf("the staged copy has %s, which the backup's has not", e.Path)
		}
		if !sameWith(e, b, ignoreMode) {
			return fmt.Errorf("the staged %s is not the backup's: %s", e.Path, describe(e, b))
		}
		delete(w, e.Path)
	}
	for p := range w {
		return fmt.Errorf("the staged copy has no %s", p)
	}
	return nil
}

// seed fills dst with the home's own tree at src, leaving out what the manifest excludes: a hard link per file where the home's file may be
// linked, a copy where it may only be read, nothing where it cannot be read (it is then fetched). Directories are made writable (0700) while the
// tree is filled; modes holds the home's permission bits of each ("" is the root). A home without the tree seeds nothing.
func seed(ctx context.Context, src, dst string, excludes []string, out *Staged) (map[string]fs.FileMode, error) {
	modes := map[string]fs.FileMode{}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(src)
	if err != nil || !st.IsDir() {
		if err == nil || os.IsNotExist(err) {
			return modes, nil
		}
		return nil, err
	}
	modes[""] = st.Mode().Perm()
	src = filepath.Clean(src)
	err = filepath.WalkDir(src, func(p string, de fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if os.IsNotExist(err) || os.IsPermission(err) {
				return nil // a directory it may not read: what is under it is fetched
			}
			return err
		}
		if p == src {
			return nil
		}
		rel, err := filepath.Rel(src, p)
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
		target := filepath.Join(dst, filepath.FromSlash(rel))
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.IsDir():
			modes[rel] = info.Mode().Perm()
			return os.Mkdir(target, 0o700)
		case info.Mode().IsRegular():
			if err := linkFile(p, target); err == nil {
				out.Linked++
				return nil
			}
			switch err := copyReadable(p, target, info); {
			case err == nil:
				out.Copied++
			case os.IsPermission(err):
			default:
				return err
			}
		}
		return nil
	})
	return modes, err
}

// linkFile is os.Link (a test refuses it, as protected_hardlinks does another user's file).
var linkFile = os.Link

// copyReadable copies a regular file it may read but not link (another user's, under protected_hardlinks), with its permission bits and time.
func copyReadable(src, dst string, info fs.FileInfo) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(dst, info.Mode().Perm())
	}
	if err != nil {
		os.Remove(dst)
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}
