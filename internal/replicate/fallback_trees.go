// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// FallbackTree is one directory tree this host keeps a copy of.
type FallbackTree struct {
	Name     string   // the owner's name for it
	Standby  string   // the old pull's copy on this host (absolute): what Hermes's copy is compared with
	Excludes []string // the manifest's exclude patterns, applied to the old copy as the owner applies them to the source
	// IgnoreMode leaves permission bits out of the comparison with the old copy (see CompareOptions); Hermes's own copy always keeps them.
	IgnoreMode bool
}

// Defaults of the tree copy.
const (
	DefaultMaxTreeBytes = 2 << 30         // the most one run copies unless it is started by hand with --large
	DefaultMoving       = 5 * time.Minute // a file that differs and changed within this long of the old copy is moving, not a mismatch
	maxStoredDiffs      = 50
)

type treeCaches struct{ old, rep HashCache }

func (f *Fallback) caches(service, tree string) *treeCaches {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.treeCaches == nil {
		f.treeCaches = map[string]*treeCaches{}
	}
	k := service + "\x00" + tree
	if f.treeCaches[k] == nil {
		f.treeCaches[k] = &treeCaches{old: HashCache{}, rep: HashCache{}}
	}
	return f.treeCaches[k]
}

func (f *Fallback) maxManifest() int64 {
	if f.MaxManifest > 0 {
		return f.MaxManifest
	}
	return maxManifestBytes
}

// fetchManifest asks the owner for a tree's manifest and checks every entry before anything is done with it.
func (f *Fallback) fetchManifest(ctx context.Context, s FallbackService, tree string) (*Manifest, error) {
	var tm TreeManifest
	if _, err := f.getJSON(ctx, s, fmt.Sprintf("%s/%s/tree/%s", f.base(s), url.PathEscape(s.Name), url.PathEscape(tree)), &tm, f.maxManifest()); err != nil {
		return nil, err
	}
	if tm.Manifest == nil {
		return nil, fmt.Errorf("the owner sent no manifest")
	}
	seen := make(map[string]bool, len(tm.Manifest.Entries))
	for _, e := range tm.Manifest.Entries {
		if err := validRel(e.Path); err != nil {
			return nil, fmt.Errorf("the owner's manifest has a bad path: %w", err)
		}
		if seen[e.Path] {
			return nil, fmt.Errorf("the owner's manifest lists %q twice", e.Path)
		}
		seen[e.Path] = true
		switch e.Type {
		case "file":
			if e.Size < 0 || len(e.SHA256) != 64 {
				return nil, fmt.Errorf("the owner's manifest has an incomplete entry for %q", e.Path)
			}
		case "dir", "symlink":
		default:
			return nil, fmt.Errorf("the owner's manifest has an entry of type %q for %q", e.Type, e.Path)
		}
	}
	sort.Slice(tm.Manifest.Entries, func(i, j int) bool { return tm.Manifest.Entries[i].Path < tm.Manifest.Entries[j].Path })
	return tm.Manifest, nil
}

// fetchTreeFile downloads one file of a tree into dst (a temporary name in the replica) and checks it against its manifest entry. changed is true when the
// file is no longer what the manifest said (it was written meanwhile): not an error, the next round gets it.
func (f *Fallback) fetchTreeFile(ctx context.Context, s FallbackService, tree string, e Entry, dst string) (changed bool, err error) {
	u := fmt.Sprintf("%s/%s/tree/%s/file?path=%s", f.base(s), url.PathEscape(s.Name), url.PathEscape(tree), url.QueryEscape(e.Path))
	resp, err := f.get(ctx, s, u)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return true, nil // gone, or no longer listed, since the manifest was made
	}
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, fmt.Errorf("the owner answered %s", resp.Status)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, e.Size+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return false, err
	}
	if n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
		os.Remove(dst)
		return true, nil // it changed after the manifest
	}
	return false, nil
}

// errNoAnswer is a file the owner gave no answer for: the connection failed.
var errNoAnswer = errors.New("the owner does not answer")

// maxNoAnswer is how many files in a row may get no answer before the rest of a plan is left: each can take half a minute to fail.
const maxNoAnswer = 3

// treeApply carries out a plan in dir, the replica. Every path is validated and checked not to lead through a symlink; a failure on one file does not stop the
// others, but an owner that stops answering does, and so does the end of ctx. Directories get their final permissions last, so that they are writable while they
// are filled.
type treeApplied struct {
	Fetched, Changed, Failed int
	Bytes                    int64
	FirstError               error
}

func (f *Fallback) treeApply(ctx context.Context, s FallbackService, tree, dir string, plan CopyPlan) treeApplied {
	var r treeApplied
	fail := func(err error) {
		r.Failed++
		if r.FirstError == nil {
			r.FirstError = err
		}
	}
	for _, rel := range plan.Delete {
		if ctx.Err() != nil {
			fail(context.Cause(ctx))
			return r
		}
		p, err := safeJoin(dir, rel)
		if err != nil {
			fail(err)
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			fail(err)
		}
	}
	type dmode struct {
		path string
		mode os.FileMode
	}
	var dirs []dmode
	for _, e := range plan.Mkdir {
		p, err := safeJoin(dir, e.Path)
		if err != nil {
			fail(err)
			continue
		}
		if fi, err := os.Lstat(p); err == nil && !fi.IsDir() {
			os.RemoveAll(p) // a file or a link becomes a directory
		}
		if err := os.MkdirAll(p, 0o700); err != nil {
			fail(err)
			continue
		}
		dirs = append(dirs, dmode{p, e.Mode})
	}
	noAnswer := 0
	for _, e := range plan.Fetch {
		if ctx.Err() != nil {
			fail(context.Cause(ctx))
			break
		}
		if noAnswer >= maxNoAnswer {
			fail(fmt.Errorf("the rest was left: %w", errNoAnswer))
			break
		}
		p, err := safeJoin(dir, e.Path)
		if err != nil {
			fail(err)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			fail(err)
			continue
		}
		if fi, err := os.Lstat(p); err == nil && (fi.IsDir() || e.Type == "symlink") {
			os.RemoveAll(p) // a directory is replaced by a file or a link, a link by a link
		} else if err == nil && fi.Mode()&os.ModeSymlink != 0 {
			os.Remove(p) // a link is replaced by a file, never written through
		}
		if e.Type == "symlink" {
			if err := os.Symlink(e.Link, p); err != nil {
				fail(err)
			} else {
				r.Fetched++
			}
			continue
		}
		tmp := filepath.Join(filepath.Dir(p), fmt.Sprintf(".fetch-%d-%s", time.Now().UnixNano(), path.Base(e.Path)))
		changed, err := f.fetchTreeFile(ctx, s, tree, e, tmp)
		if errors.Is(err, errNoAnswer) {
			noAnswer++
		} else {
			noAnswer = 0
		}
		if err == nil && !changed && ctx.Err() != nil {
			os.Remove(tmp)
			err = context.Cause(ctx)
		}
		switch {
		case err != nil:
			fail(fmt.Errorf("fetching %s: %w", e.Path, err))
			continue
		case changed:
			r.Changed++
			continue
		}
		if err := os.Chmod(tmp, e.Mode); err != nil {
			os.Remove(tmp)
			fail(err)
			continue
		}
		mt := time.Unix(0, e.MTime)
		os.Chtimes(tmp, mt, mt)
		if err := os.Rename(tmp, p); err != nil {
			os.Remove(tmp)
			fail(err)
			continue
		}
		r.Fetched++
		r.Bytes += e.Size
	}
	for i := len(dirs) - 1; i >= 0; i-- { // deepest first, so a read-only parent does not stop the children
		os.Chmod(dirs[i].path, dirs[i].mode)
	}
	return r
}

// TreeOptions are what a run of a tree comparison may do beyond the service's mode.
type TreeOptions struct {
	Apply bool // copy even though the manifest says dry-run (a person ran it)
	Large bool // allow more than the byte bound
	// Shrink allows an install that takes most of the data out of the standby copy (a person ran it, and knows why)
	Shrink bool
}

// treeVerdict compares Hermes's view of the tree (the source, or after a copy the replica) with the old pull's copy and records the run.
func (f *Fallback) compareTree(ctx context.Context, s FallbackService, t FallbackTree, stampAt time.Time, opt TreeOptions) (state.ReplicaRun, error) {
	started := f.now()
	subject := t.Name + "/"
	record := func(r state.ReplicaRun) state.ReplicaRun {
		r.Service, r.Subject, r.Kind, r.Started, r.Finished = s.Name, subject, manifest.KindFiles, started, f.now()
		if _, err := f.State.RecordReplicaRun(context.Background(), r); err != nil {
			f.logf("hermes: replica %s: recording: %v", s.Name, err)
		}
		return r
	}
	failed := func(err error) (state.ReplicaRun, error) {
		f.mu.Lock()
		last := f.errAt[s.Name+"/"+subject]
		due := last.IsZero() || f.now().Sub(last) >= s.Every || opt.Apply || opt.Large
		if due {
			f.errAt[s.Name+"/"+subject] = f.now()
		}
		f.mu.Unlock()
		f.logf("hermes: replica %s: %s: %v", s.Name, subject, err)
		if !due {
			return state.ReplicaRun{}, err
		}
		return record(state.ReplicaRun{Verdict: state.VerdictError, Summary: err.Error()}), err
	}
	want, err := f.fetchManifest(ctx, s, t.Name)
	if err != nil {
		return failed(fmt.Errorf("the owner's tree %s: %w", t.Name, err))
	}
	cc := f.caches(s.Name, t.Name)
	old, err := Walk(ctx, t.Standby, t.Excludes, true, cc.old)
	if err != nil {
		return failed(fmt.Errorf("reading the old pull's copy %s: %w", t.Standby, err))
	}
	mine, applied := want, treeApplied{}
	copying := (s.Mode == manifest.ModeOn || opt.Apply) && (f.Killed == nil || !f.Killed())
	if copying {
		dir := filepath.Join(f.Dir, s.Name, "tree-"+t.Name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return failed(err)
		}
		have, err := Walk(ctx, dir, nil, true, cc.rep)
		if err != nil {
			return failed(fmt.Errorf("reading Hermes's copy: %w", err))
		}
		plan := PlanCopy(have, want)
		max := s.MaxBytes
		if max <= 0 {
			max = DefaultMaxTreeBytes
		}
		if plan.Bytes() > max && !opt.Large {
			return failed(fmt.Errorf("copying %s needs %d bytes, over the bound of %d: run `hermes replicate sync %s %s --apply --large` by hand", t.Name, plan.Bytes(), max, s.Name, t.Name))
		}
		if !plan.Empty() {
			applied = f.treeApply(ctx, s, t.Name, dir, plan)
		}
		if mine, err = Walk(ctx, dir, nil, true, cc.rep); err != nil {
			return failed(fmt.Errorf("reading Hermes's copy after the copy: %w", err))
		}
	}
	newer := stampAt.Add(-s.moving()).UnixNano()
	res := CompareTreesWith(mine, old, newer, CompareOptions{IgnoreMode: t.IgnoreMode})
	run := state.ReplicaRun{Verdict: res.Verdict, Files: len(mine.Entries), Bytes: applied.Bytes}
	var paths []string
	for i, d := range res.Diffs {
		if i < maxStoredDiffs {
			run.Diffs = append(run.Diffs, state.ReplicaDiff{What: d.Path, Kind: d.Kind, Detail: d.Detail})
		}
		paths = append(paths, d.Path)
	}
	switch {
	case res.Verdict == Match:
		run.Summary = "the same as the old pull's copy"
	default:
		more := ""
		if len(paths) > 3 {
			more = fmt.Sprintf(" and %d more", len(paths)-3)
			paths = paths[:3]
		}
		run.Summary = fmt.Sprintf("%s: %s%s", res.Verdict, strings.Join(paths, ", "), more)
	}
	if copying {
		run.Summary += fmt.Sprintf(" (copied %d file(s), %d bytes", applied.Fetched, applied.Bytes)
		if applied.Changed > 0 {
			run.Summary += fmt.Sprintf(", %d changed while copying", applied.Changed)
		}
		if applied.Failed > 0 {
			run.Summary += fmt.Sprintf(", %d failed: %v", applied.Failed, applied.FirstError)
		}
		run.Summary += ")"
	}
	if res.Verdict == Mismatch {
		f.logf("hermes: replica %s: tree %s differs from the old pull's copy: %s", s.Name, t.Name, strings.Join(paths, ", "))
	}
	return record(run), nil
}

func (s FallbackService) moving() time.Duration {
	if s.Moving > 0 {
		return s.Moving
	}
	return DefaultMoving
}

// SyncTree runs one tree comparison now, for a person at the command line; for a service Hermes installs here, the install of one tree or database.
func (f *Fallback) SyncTree(ctx context.Context, service, tree string, opt TreeOptions) (state.ReplicaRun, error) {
	f.initMaps() // a sync by hand has no tick to make them: its first error wrote to a nil map (found 2026-10-23, Gitea's first copy to Prometheus)
	for _, s := range f.Services {
		if s.Name != service {
			continue
		}
		for _, t := range s.Trees {
			if t.Name == tree {
				stampAt := f.now()
				if s.InstalledStamp != "" {
					if st, err := os.Stat(s.InstalledStamp); err == nil {
						stampAt = st.ModTime()
					}
				}
				if s.Install != nil {
					// Hermes installs this service's copies: a sync by hand is the install, with --large for a first copy over the bound
					// (the daemon's message says to run this; it compared only, and nothing was installed: 2026-10-23, Gitea on Prometheus)
					return f.installByHand(ctx, s, opt, func(ctx context.Context) (state.ReplicaRun, error) { return f.installTree(ctx, s, t, opt) })
				}
				return f.compareTree(ctx, s, t, stampAt, opt)
			}
		}
		for _, sub := range s.Subjects {
			if sub.Name == tree && s.Install != nil { // a database: what the daemon refused to install, once a person has looked
				return f.installByHand(ctx, s, opt, func(ctx context.Context) (state.ReplicaRun, error) { return f.installDatabase(ctx, s, sub, opt) })
			}
		}
	}
	return state.ReplicaRun{}, fmt.Errorf("no tree (or installed database) %q of service %q is replicated to this host", tree, service)
}

// installByHand runs one install of a service for a person: as the daemon would, under the service's lock.
func (f *Fallback) installByHand(ctx context.Context, s FallbackService, opt TreeOptions, install func(context.Context) (state.ReplicaRun, error)) (state.ReplicaRun, error) {
	if s.Mode != manifest.ModeOn && !opt.Apply {
		return state.ReplicaRun{}, fmt.Errorf("the manifest says %s for %s: add --apply to install by hand", s.Mode, s.Name)
	}
	if err := f.canInstallByHand(ctx, s); err != nil {
		return state.ReplicaRun{}, err
	}
	unlock, err := f.installLock(ctx, s.Name, 30*time.Minute)
	if err != nil {
		return state.ReplicaRun{}, err
	}
	defer unlock()
	if err := f.canInstallByHand(ctx, s); err != nil { // again: the wait for the lock can be long
		return state.ReplicaRun{}, err
	}
	ctx, over := f.untilPromoted(ctx, s.Install)
	defer over()
	return install(ctx)
}

// installDatabase installs the owner's newest generation of one database.
func (f *Fallback) installDatabase(ctx context.Context, s FallbackService, sub FallbackSubject, opt TreeOptions) (state.ReplicaRun, error) {
	var idx Index
	if _, err := f.getJSON(ctx, s, f.base(s)+"/"+url.PathEscape(s.Name), &idx, maxIndexBytes); err != nil {
		return state.ReplicaRun{}, fmt.Errorf("asking the owner for the index: %w", err)
	}
	for _, sn := range idx.Snapshots {
		if sn.Name != sub.Name {
			continue
		}
		if err := f.installOne(ctx, s, idx, sub, sn, true, opt.Shrink); err != nil {
			return state.ReplicaRun{}, err
		}
		runs, err := f.State.ReplicaRuns(ctx, s.Name, sub.Name, time.Unix(0, 0), 1)
		if err != nil || len(runs) == 0 {
			return state.ReplicaRun{Verdict: state.VerdictInstalled}, err
		}
		return runs[0], nil
	}
	return state.ReplicaRun{}, fmt.Errorf("the owner's generation %s has no %s", idx.Gen, sub.Name)
}

// canInstallByHand refuses a sync by hand into the standby when the daemon would not install: this host promoted, the standby container running,
// the kill switch set, or the manifest's dry-run without --apply (checked by the caller).
func (f *Fallback) canInstallByHand(ctx context.Context, s FallbackService) error {
	in := s.Install
	switch {
	case f.Killed != nil && f.Killed():
		return fmt.Errorf("not installing: the kill switch is set")
	case in.Promoted != nil && in.Promoted():
		return fmt.Errorf("not installing: this host is promoted, its standby copies serve")
	}
	if in.InUse != nil {
		used, err := in.InUse(ctx)
		if err != nil {
			return fmt.Errorf("is the standby container running: %w", err)
		}
		if used {
			return fmt.Errorf("not installing: the standby container runs here, so its copy is in use (stop it first)")
		}
	}
	return nil
}
