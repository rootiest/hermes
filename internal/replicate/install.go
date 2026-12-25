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
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// StandbyInstall is how a fallback installs its verified copies into the standby path, the old pull's job (docs/rollout/replication.md, the cutover): what it must
// not install over, and how a service that runs here live is stopped around the replace.
type StandbyInstall struct {
	// Promoted says this host serves the standby copies (its promoted marker is there): nothing is installed over a copy in use, as the old pull.
	Promoted func() bool
	// InUse says the service's standby container runs here although it is not promoted (a test, a promotion since undone): not installed now.
	InUse func(ctx context.Context) (bool, error)
	// Stop and Start bracket the replace of a service that runs here live (ntfy on Atlas); nil for a stopped standby copy. Start runs even when
	// the replace failed.
	Stop, Start func(ctx context.Context) error
	// Root says the standby files are root-owned: Fallback.RootReplace and RootHash do the work in the helper container.
	Root bool
}

// OldPullWindow is how recently the old pull's stamp may have changed for it to count as still running: Hermes does not install while it does, so
// that two copiers never write the same standby copy.
const OldPullWindow = 15 * time.Minute

// PromotedGrace is how long an install that is under way when this host is promoted may go on, so that the copy about to serve is whole; then it stops
// where it is. PromotedWait is how long a promotion waits for the installs to end before it starts the copies: the grace, and time for the last file.
const (
	PromotedGrace = 45 * time.Second
	PromotedWait  = 60 * time.Second
)

// errPromoted stops an install the promotion did not wait for any longer.
var errPromoted = errors.New("stopped: this host was promoted while the install ran, and its standby copies serve")

// untilPromoted is ctx for an install that has found this host not promoted: it ends PromotedGrace after the promoted marker appears, with errPromoted
// as its cause. The returned func ends it when the install is over.
func (f *Fallback) untilPromoted(ctx context.Context, in *StandbyInstall) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	if in.Promoted == nil {
		return ctx, func() { cancel(nil) }
	}
	grace := f.PromotedGrace
	if grace <= 0 {
		grace = PromotedGrace
	}
	go func() {
		t := time.NewTicker(min(time.Second, grace/4+1))
		defer t.Stop()
		var end <-chan time.Time
		for {
			switch promoted := in.Promoted(); {
			case !promoted:
				end = nil // none, or undone
			case end == nil:
				end = time.After(grace)
			}
			select {
			case <-ctx.Done():
				return
			case <-end:
				cancel(errPromoted)
				return
			case <-t.C:
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

// installService is a fallback's run for a service whose standby copies Hermes installs: each database of the generation fetched and checked as for a
// comparison, then installed into its standby path unless it is already there. Nothing is installed while this host is promoted, while the standby
// container runs, or while the old pull is still at work.
func (f *Fallback) installService(ctx context.Context, s FallbackService, idx Index) {
	started := f.now()
	in := s.Install
	if in.Promoted != nil && in.Promoted() {
		f.setWaiting(s.Name, "promoted", "not installing: this host is promoted, its standby copies serve")
		return
	}
	if s.InstalledStamp != "" {
		if st, err := os.Stat(s.InstalledStamp); err == nil && f.now().Sub(st.ModTime()) < OldPullWindow {
			err := fmt.Errorf("the old pull wrote %s %s ago: it is still running, and Hermes does not install beside it (retire it first)",
				s.InstalledStamp, f.now().Sub(st.ModTime()).Round(time.Second))
			for _, sub := range s.Subjects {
				f.fetchError(s, sub.Name, started, err)
			}
			f.markDone(s, idx, started)
			return
		}
	}
	if in.InUse != nil {
		used, err := in.InUse(ctx)
		if err != nil {
			for _, sub := range s.Subjects {
				f.fetchError(s, sub.Name, started, fmt.Errorf("is the standby container running: %w", err))
			}
			return
		}
		if used {
			f.setWaiting(s.Name, "in-use", "not installing: the standby container runs here, so its copy is in use")
			return // the generation is tried again once it stops
		}
	}
	unlock, err := f.installLock(ctx, s.Name, 0)
	if err != nil {
		f.setWaiting(s.Name, "busy", "not installing: "+err.Error())
		return // tried again at the next run
	}
	defer unlock()
	if in.Promoted != nil && in.Promoted() { // again, under the lock: a move sets the marker, then installs its last copy under it
		f.setWaiting(s.Name, "promoted", "not installing: this host is promoted, its standby copies serve")
		return
	}
	if why, held := Held(f.Dir, s.Name, f.now()); held { // under the lock: a pair update sets its hold, then waits for the lock (hermes #310)
		f.setWaiting(s.Name, "held", "not installing: "+why)
		return // the generation is tried again once the hold ends
	}
	f.removeShadowCopies(s) // under the lock, so a sync by hand is not copying meanwhile
	ctx, over := f.untilPromoted(ctx, in)
	defer over()

	byName := map[string]Snapshot{}
	for _, sn := range idx.Snapshots {
		byName[sn.Name] = sn
	}
	for _, sub := range s.Subjects {
		sn, ok := byName[sub.Name]
		if !ok {
			why := idx.Errors[sub.Name]
			if why == "" {
				why = "the owner's snapshot does not include it"
			}
			f.fetchError(s, sub.Name, started, fmt.Errorf("%s", why))
			continue
		}
		_ = f.installOne(ctx, s, idx, sub, sn, false, false) // recorded: the daemon goes on with the others
	}
	for _, t := range s.Trees {
		f.installTree(ctx, s, t, TreeOptions{})
	}
	if errors.Is(context.Cause(ctx), errPromoted) { // the generation is not handled: it is tried again if the promotion is undone
		f.setWaiting(s.Name, "promoted", "not installing: this host is promoted, its standby copies serve")
		return
	}
	f.setWaiting(s.Name, "", "")
	f.markDone(s, idx, started)
}

// installOne installs one database (the error is also recorded and logged, as the daemon has it). Unless always is set (a planned move's last copy), a
// service that runs here live is not stopped for a copy that differs only in what the subject's InstallIgnore names. Unless shrink is set, a copy under a
// quarter of the standby copy's size is refused.
func (f *Fallback) installOne(ctx context.Context, s FallbackService, idx Index, sub FallbackSubject, sn Snapshot, always, shrink bool) error {
	started := f.now()
	in := s.Install
	have, err := f.hashOf(ctx, sub.Standby, in.Root)
	if err != nil {
		err := fmt.Errorf("reading the standby copy %s: %w", sub.Standby, err)
		f.fetchError(s, sub.Name, started, err)
		return err
	}
	run := state.ReplicaRun{Service: s.Name, Subject: sub.Name, Kind: manifest.KindSQLite, Started: started, Verdict: state.VerdictInstalled, Bytes: sn.Bytes}
	if have == sn.SHA256 {
		run.Finished, run.Summary = f.now(), "unchanged: the standby copy is already generation "+idx.Gen
		f.record(s, run)
		return nil
	}
	if st, err := os.Stat(sub.Standby); err == nil && !shrink && sn.Bytes < st.Size()/minDatabasePart {
		err := fmt.Errorf("not installing %s: the owner's copy has %d bytes and the standby copy %d, so most of the data is gone there. If that is right, run `hermes replicate sync %s %s --apply --large` by hand",
			sub.Name, sn.Bytes, st.Size(), s.Name, sub.Name)
		f.fetchError(s, sub.Name, started, err)
		return err
	}
	dir := filepath.Join(f.Dir, s.Name)
	tmp, err := f.fetch(ctx, s, idx.Gen, sn, dir)
	if err != nil {
		err := fmt.Errorf("fetching %s: %w", sub.Name, err)
		f.fetchError(s, sub.Name, started, err)
		return err
	}
	defer os.Remove(tmp)
	if in.Stop != nil && !always && have != "" && f.sameButIgnored(ctx, tmp, sub) {
		run.Finished, run.Summary = f.now(), "unchanged: generation "+idx.Gen+" differs from the copy in use only in "+strings.Join(sub.InstallIgnore, ", ")
		f.record(s, run)
		return nil
	}
	if err := context.Cause(ctx); err != nil {
		f.fetchError(s, sub.Name, started, err)
		return err
	}
	// what follows is not cut short: a stopped service is started again, and the helper container is not left at work on its own
	whole := context.WithoutCancel(ctx)
	if in.Stop != nil {
		if err := in.Stop(whole); err != nil {
			err := fmt.Errorf("stopping %s to install: %w", s.Name, err)
			f.fetchError(s, sub.Name, started, err)
			return err
		}
	}
	if err = context.Cause(ctx); err == nil {
		err = f.replace(whole, tmp, sub.Standby, in.Root)
	}
	if in.Start != nil {
		if serr := in.Start(whole); serr != nil {
			err = errors.Join(err, fmt.Errorf("starting %s again: %w", s.Name, serr))
		}
	}
	if err != nil {
		err := fmt.Errorf("installing %s into %s: %w", sub.Name, sub.Standby, err)
		f.fetchError(s, sub.Name, started, err)
		return err
	}
	run.Finished, run.Summary = f.now(), fmt.Sprintf("installed generation %s (%d bytes) into %s", idx.Gen, sn.Bytes, sub.Standby)
	f.record(s, run)
	f.logf("hermes: replica %s: %s", s.Name, run.Summary)
	return nil
}

// An owner whose data is gone (an empty folder where a mount should be, a restore into the wrong place) must not empty its standby copies too: unless a
// person asks for it (TreeOptions.Shrink), nothing is installed from a tree that is empty, or that lacks more than half of the standby's files and at
// least minLostFiles of them, or from a database under 1/minDatabasePart of the standby copy's size (both are compact copies, so size is content).
const (
	minLostFiles    = 10
	minDatabasePart = 4
)

// lostFiles is how many files the plan would delete from the standby tree have, of how many, and whether that is too much to be believed.
func lostFiles(have, want *Manifest, plan CopyPlan) (lost, of int, tooMany bool) {
	files := map[string]bool{}
	for _, e := range have.Entries {
		if e.Type != "dir" {
			files[e.Path] = true
		}
	}
	for _, p := range plan.Delete {
		if files[p] {
			lost++
		}
	}
	empty := !slices.ContainsFunc(want.Entries, func(e Entry) bool { return e.Type != "dir" })
	return lost, len(files), lost > 0 && empty || lost >= minLostFiles && 2*lost > len(files)
}

// sameButIgnored says whether the fetched copy and the standby copy hold the same data apart from the subject's InstallIgnore. A copy that cannot be
// read is not the same: it is installed over.
func (f *Fallback) sameButIgnored(ctx context.Context, fetched string, sub FallbackSubject) bool {
	if len(sub.InstallIgnore) == 0 {
		return false
	}
	mine, err := digestWithout(ctx, fetched, f.wait(), sub.InstallIgnore)
	if err != nil {
		return false
	}
	have, err := digestWithout(ctx, sub.Standby, f.wait(), sub.InstallIgnore)
	if err != nil {
		f.logf("hermes: replica: reading the copy in use %s: %v (installing the new one)", sub.Standby, err)
		return false
	}
	return Compare(have, mine, nil).Verdict == Match
}

func (f *Fallback) record(s FallbackService, run state.ReplicaRun) {
	if _, err := f.State.RecordReplicaRun(context.Background(), run); err != nil {
		f.logf("hermes: replica %s: recording: %v", s.Name, err)
	}
}

// hashOf is the SHA-256 of a standby file, "" when there is none yet.
func (f *Fallback) hashOf(ctx context.Context, path string, root bool) (string, error) {
	if root {
		if f.RootHash == nil {
			return "", errors.New("the standby copy is root-owned and no helper container is configured")
		}
		return f.RootHash(ctx, path)
	}
	h, err := fileSHA256(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return h, err
}

func (f *Fallback) replace(ctx context.Context, src, dst string, root bool) error {
	if root {
		if f.RootReplace == nil {
			return errors.New("the standby copy is root-owned and no helper container is configured")
		}
		return f.RootReplace(ctx, src, dst)
	}
	return ReplaceFile(src, dst)
}

func fileSHA256(path string) (string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	h := sha256.New()
	if _, err := io.Copy(h, fh); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ReplaceFile puts a copy of src at dst the way the old pull did, so a reader never sees half of it: written beside dst, synced, renamed over it,
// with dst's owner and permissions when it existed; then the database's -wal and -shm files are removed (they belong to the copy replaced).
func ReplaceFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	mode, uid, gid := os.FileMode(0o644), -1, -1
	if st, err := os.Stat(dst); err == nil {
		mode = st.Mode().Perm()
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(sys.Uid), int(sys.Gid)
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".hermes-new"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, mode)
	}
	if err == nil && uid >= 0 && (uid != os.Getuid() || gid != os.Getgid()) {
		err = os.Chown(tmp, uid, gid)
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	for _, ext := range []string{"-wal", "-shm"} {
		if err := os.Remove(dst + ext); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// installTree installs one file tree into its standby path: the standby walked with the tree's excludes (so what is excluded, the service's
// database among it, is never deleted), anything not Hermes's user's handed back to it through the helper container first (as the old pull
// re-owned what a standby container had chowned), the plan applied in place, and the result checked against the owner's manifest.
// opt.Large (a sync by hand) allows more than the byte bound: a first copy. opt.Shrink allows a tree that lost most of its files.
func (f *Fallback) installTree(ctx context.Context, s FallbackService, t FallbackTree, opt TreeOptions) (state.ReplicaRun, error) {
	started := f.now()
	subject := t.Name + "/"
	run := state.ReplicaRun{Service: s.Name, Subject: subject, Kind: manifest.KindFiles, Started: started}
	fail := func(err error) (state.ReplicaRun, error) {
		if why := context.Cause(ctx); errors.Is(why, errPromoted) && !errors.Is(err, why) {
			err = fmt.Errorf("%w (%v)", why, err)
		}
		run.Finished, run.Verdict, run.Summary = f.now(), state.VerdictError, err.Error()
		f.record(s, run)
		f.logf("hermes: replica %s: %s: %v", s.Name, subject, err)
		return run, err
	}
	want, err := f.fetchManifest(ctx, s, t.Name)
	if err != nil {
		return fail(fmt.Errorf("the owner's tree %s: %w", t.Name, err))
	}
	if err := os.MkdirAll(t.Standby, 0o755); err != nil {
		return fail(err)
	}
	if foreign, err := notOurs(t.Standby); err != nil {
		return fail(fmt.Errorf("reading the standby %s: %w", t.Standby, err))
	} else if foreign {
		if f.RootChown == nil {
			return fail(fmt.Errorf("the standby %s holds files that are not Hermes's user's and no helper container is configured", t.Standby))
		}
		if err := context.Cause(ctx); err != nil {
			return fail(err)
		}
		if err := f.RootChown(context.WithoutCancel(ctx), t.Standby); err != nil {
			return fail(fmt.Errorf("handing %s back to Hermes's user: %w", t.Standby, err))
		}
		f.logf("hermes: replica %s: re-owned %s", s.Name, t.Standby)
	}
	cc := f.caches(s.Name, t.Name)
	have, err := Walk(ctx, t.Standby, t.Excludes, true, cc.old)
	if err != nil {
		return fail(fmt.Errorf("reading the standby %s: %w", t.Standby, err))
	}
	plan := PlanCopy(have, want)
	max := s.MaxBytes
	if max <= 0 {
		max = DefaultMaxTreeBytes
	}
	if plan.Bytes() > max && !opt.Large {
		return fail(fmt.Errorf("installing %s needs %d bytes, over the bound of %d: run `hermes replicate sync %s %s --apply --large` by hand", t.Name, plan.Bytes(), max, s.Name, t.Name))
	}
	if lost, of, tooMany := lostFiles(have, want, plan); tooMany && !opt.Shrink {
		return fail(fmt.Errorf("not installing %s: the owner's tree lacks %d of the standby's %d files. If that is right, run `hermes replicate sync %s %s --apply --large` by hand", t.Name, lost, of, s.Name, t.Name))
	}
	var applied treeApplied
	if !plan.Empty() {
		applied = f.treeApply(ctx, s, t.Name, t.Standby, plan)
	}
	if err := context.Cause(ctx); err != nil {
		return fail(fmt.Errorf("%w; %d of %d file(s) were installed", err, applied.Fetched, len(plan.Fetch)))
	}
	after, err := Walk(ctx, t.Standby, t.Excludes, true, cc.old)
	if err != nil {
		return fail(fmt.Errorf("reading the standby after the install: %w", err))
	}
	res := CompareTreesWith(after, want, f.now().Add(-s.moving()).UnixNano(), CompareOptions{IgnoreMode: t.IgnoreMode})
	run.Finished, run.Files, run.Bytes = f.now(), len(after.Entries), applied.Bytes
	switch {
	case applied.Failed > 0:
		run.Verdict, run.Summary = state.VerdictError, fmt.Sprintf("installed %d file(s), %d failed: %v", applied.Fetched, applied.Failed, applied.FirstError)
	case res.Verdict == Mismatch:
		run.Verdict, run.Summary = state.VerdictError, fmt.Sprintf("installed %d file(s), and the standby still differs from the owner's tree in %d place(s)", applied.Fetched, len(res.Diffs))
	case plan.Empty():
		run.Verdict, run.Summary = state.VerdictInstalled, "unchanged: the standby is the owner's tree"
	default:
		run.Verdict, run.Summary = state.VerdictInstalled, fmt.Sprintf("installed %d file(s), %d bytes, %d removed into %s", applied.Fetched, applied.Bytes, len(plan.Delete), t.Standby)
		if applied.Changed > 0 || res.Verdict != Match {
			run.Summary += fmt.Sprintf(" (%d changed on the owner while copying: the next run takes them)", applied.Changed+len(res.Diffs))
		}
	}
	f.record(s, run)
	if run.Verdict == state.VerdictInstalled && !plan.Empty() {
		f.logf("hermes: replica %s: %s", s.Name, run.Summary)
	}
	if run.Verdict == state.VerdictError {
		return run, errors.New(run.Summary)
	}
	return run, nil
}

// currentUID is this process's user (a variable for the tests).
var currentUID = os.Getuid

// notOurs says whether anything in the tree belongs to another user than this process's.
func notOurs(root string) (bool, error) {
	uid := currentUID()
	found := false
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if sys, ok := info.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != uid {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found, err
}

// InstallNow installs one service's newest generation and its trees here at once, whatever the schedule (a planned move, docs/rollout/gitea-move.md P2): the
// stopped home's last copy. The generation must have been taken at or after `after` (the home's stop), so nothing older than the stop is
// started, and it must hold every subject. It does not wait on this host's promoted marker (the move sets it first, so that the daemon keeps
// away from what it installs), but it does on the kill switch and a running standby container. opt.Large lets a tree pass the byte bound, opt.Shrink a home that lost most of its data. It holds
// the service's install lock, so a scheduled install that began before the marker ends first. A service with several databases could be left
// with some of them installed when one fails: the move is undone, and the next scheduled install puts the standby right (Gitea has one).
func (f *Fallback) InstallNow(ctx context.Context, service string, after time.Time, opt TreeOptions) error {
	f.initMaps()
	var s FallbackService
	found := false
	for _, c := range f.Services {
		if c.Name == service {
			s, found = c, true
		}
	}
	switch {
	case !found:
		return fmt.Errorf("this host keeps no replica of %q", service)
	case s.Install == nil:
		return fmt.Errorf("Hermes does not install %s's copies here (the old pull does)", service)
	case f.Killed != nil && f.Killed():
		return errors.New("not installing: the kill switch is set")
	}
	if s.Install.InUse != nil {
		used, err := s.Install.InUse(ctx)
		if err != nil {
			return fmt.Errorf("is the standby container running: %w", err)
		}
		if used {
			return errors.New("not installing: the standby container runs here, so its copy is in use")
		}
	}
	unlock, err := f.installLock(ctx, s.Name, 30*time.Minute) // a scheduled install already running ends first
	if err != nil {
		return err
	}
	defer unlock()
	if why, held := Held(f.Dir, s.Name, f.now()); held {
		return errors.New("not installing: " + why)
	}
	in := *s.Install
	in.Promoted, s.Install = nil, &in // the marker is the move's own
	started := f.now()
	var idx Index
	if _, err := f.getJSON(ctx, s, f.base(s)+"/"+url.PathEscape(s.Name), &idx, maxIndexBytes); err != nil {
		return fmt.Errorf("asking the owner for the index: %w", err)
	}
	if idx.TakenAt.Before(after) {
		return fmt.Errorf("the owner's newest generation %s was taken at %s, before %s: not the last copy", idx.Gen, idx.TakenAt.Format(time.RFC3339), after.UTC().Format(time.RFC3339))
	}
	if len(idx.Errors) > 0 {
		return fmt.Errorf("the owner's generation %s misses a subject: %v", idx.Gen, idx.Errors)
	}
	byName := map[string]Snapshot{}
	for _, sn := range idx.Snapshots {
		byName[sn.Name] = sn
	}
	for _, sub := range s.Subjects {
		sn, ok := byName[sub.Name]
		if !ok {
			return fmt.Errorf("the owner's generation %s has no %s", idx.Gen, sub.Name)
		}
		if err := f.installOne(ctx, s, idx, sub, sn, true, opt.Shrink); err != nil {
			return err
		}
	}
	for _, t := range s.Trees {
		if _, err := f.installTree(ctx, s, t, opt); err != nil {
			return err
		}
	}
	f.markDone(s, idx, started)
	return nil
}
