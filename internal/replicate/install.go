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
	"os"
	"path/filepath"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// StandbyInstall is how a fallback installs its verified copies into the standby path, the old pull's job (docs/m3.md, the cutover): what it must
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
		if !f.installOne(ctx, s, idx, sub, sn) {
			return // waiting (the standby container runs): the generation is tried again
		}
	}
	f.setWaiting(s.Name, "", "")
	f.markDone(s, idx, started)
}

func (f *Fallback) markDone(s FallbackService, idx Index, started time.Time) {
	f.mu.Lock()
	f.done[s.Name], f.compared[s.Name] = idx.Gen, started
	f.mu.Unlock()
}

// installOne installs one database; false when it is waiting for the standby container to stop.
func (f *Fallback) installOne(ctx context.Context, s FallbackService, idx Index, sub FallbackSubject, sn Snapshot) bool {
	started := f.now()
	in := s.Install
	have, err := f.hashOf(ctx, sub.Standby, in.Root)
	if err != nil {
		f.fetchError(s, sub.Name, started, fmt.Errorf("reading the standby copy %s: %w", sub.Standby, err))
		return true
	}
	run := state.ReplicaRun{Service: s.Name, Subject: sub.Name, Kind: manifest.KindSQLite, Started: started, Verdict: state.VerdictInstalled, Bytes: sn.Bytes}
	if have == sn.SHA256 {
		run.Finished, run.Summary = f.now(), "unchanged: the standby copy is already generation "+idx.Gen
		f.record(s, run)
		return true
	}
	if in.InUse != nil {
		used, err := in.InUse(ctx)
		if err != nil {
			f.fetchError(s, sub.Name, started, fmt.Errorf("is the standby container running: %w", err))
			return true
		}
		if used {
			f.setWaiting(s.Name, "in-use", "not installing: the standby container runs here, so its copy is in use")
			return false
		}
	}
	dir := filepath.Join(f.Dir, s.Name)
	tmp, err := f.fetch(ctx, s, idx.Gen, sn, dir)
	if err != nil {
		f.fetchError(s, sub.Name, started, fmt.Errorf("fetching %s: %w", sub.Name, err))
		return true
	}
	defer os.Remove(tmp)
	if in.Stop != nil {
		if err := in.Stop(ctx); err != nil {
			f.fetchError(s, sub.Name, started, fmt.Errorf("stopping %s to install: %w", s.Name, err))
			return true
		}
	}
	err = f.replace(ctx, tmp, sub.Standby, in.Root)
	if in.Start != nil {
		if serr := in.Start(ctx); serr != nil {
			err = errors.Join(err, fmt.Errorf("starting %s again: %w", s.Name, serr))
		}
	}
	if err != nil {
		f.fetchError(s, sub.Name, started, fmt.Errorf("installing %s into %s: %w", sub.Name, sub.Standby, err))
		return true
	}
	run.Finished, run.Summary = f.now(), fmt.Sprintf("installed generation %s (%d bytes) into %s", idx.Gen, sn.Bytes, sub.Standby)
	f.record(s, run)
	f.logf("hermes: replica %s: %s", s.Name, run.Summary)
	return true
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
