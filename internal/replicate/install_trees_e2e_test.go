// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// installTreeWorld is the tree world after the cutover: the old pull's stamp is an hour old and Hermes installs into the standby.
func installTreeWorld(t *testing.T) *treeWorld {
	t.Helper()
	w := newTreeWorld(t, manifest.ModeOn)
	old := time.Now().Add(-time.Hour)
	os.Chtimes(w.inst, old, old)
	w.fb.Services[0].Install = &replicate.StandbyInstall{}
	w.fb.Services[0].Every = time.Nanosecond // every generation, for the tests (the schedule spaces them out on the hosts)
	return w
}

// generation has the owner take a new generation, then the fallback run once (the old pull's stamp untouched).
func (w *treeWorld) generation(stamp string) {
	w.t.Helper()
	os.WriteFile(w.stamp, []byte(stamp+"\n"), 0o644)
	w.now = w.now.Add(time.Minute)
	w.owner.Tick(bg)
	w.fb.Tick(bg)
}

func TestHermesInstallsATreeIntoTheStandbyKeepingWhatIsExcluded(t *testing.T) {
	w := installTreeWorld(t)
	w.put(w.src, "a.txt", "A", time.Hour)
	w.put(w.src, "sub/b.txt", "B", time.Hour)
	w.put(w.old, "stale.txt", "old", time.Hour)    // gone from the owner: removed
	w.put(w.old, "queues/q1", "q", time.Hour)      // excluded: never touched
	w.put(w.old, "backup.tar.gz", "bk", time.Hour) // excluded too
	w.generation("S2")
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictInstalled || !strings.HasPrefix(r[0].Summary, "installed 2 file(s)") || !strings.Contains(r[0].Summary, "1 removed") {
		t.Fatalf("%+v", r)
	}
	for rel, want := range map[string]string{"a.txt": "A", "sub/b.txt": "B", "queues/q1": "q", "backup.tar.gz": "bk"} {
		if b, err := os.ReadFile(filepath.Join(w.old, rel)); err != nil || string(b) != want {
			t.Errorf("%s: %q %v", rel, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(w.old, "stale.txt")); !os.IsNotExist(err) {
		t.Error("a file the owner no longer has is removed")
	}
	// nothing new: unchanged
	w.generation("S3")
	if r := w.runs(); r[0].Verdict != state.VerdictInstalled || !strings.HasPrefix(r[0].Summary, "unchanged") {
		t.Errorf("%+v", r[0])
	}
	// a changed file is installed
	w.put(w.src, "a.txt", "A2", time.Hour)
	w.generation("S4")
	if b, _ := os.ReadFile(filepath.Join(w.old, "a.txt")); string(b) != "A2" {
		t.Errorf("%q", b)
	}
}

func TestTreesWaitLikeTheDatabases(t *testing.T) {
	w := installTreeWorld(t)
	promoted := true
	w.fb.Services[0].Install.Promoted = func() bool { return promoted }
	w.put(w.src, "a.txt", "A", time.Hour)
	w.generation("S2")
	if _, err := os.Stat(filepath.Join(w.old, "a.txt")); !os.IsNotExist(err) || len(w.runs()) != 0 {
		t.Fatal("promoted: nothing installed")
	}
	promoted = false
	w.fb.Tick(bg)
	if b, _ := os.ReadFile(filepath.Join(w.old, "a.txt")); string(b) != "A" {
		t.Errorf("installed once not promoted: %q", b)
	}
}

func TestATreeOverTheBoundIsNotInstalled(t *testing.T) {
	w := installTreeWorld(t)
	w.fb.Services[0].MaxBytes = 3
	w.put(w.src, "big.txt", "0123456789", time.Hour)
	w.generation("S2")
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "over the bound") {
		t.Errorf("%+v", r)
	}
}

func TestAFileGoneFromTheOwnerMidCopyLeavesTheStandbyDifferingForNow(t *testing.T) {
	w := installTreeWorld(t)
	w.put(w.src, "a.txt", "A", time.Hour)
	w.put(w.src, "b.txt", "B", time.Hour)
	w.onFile = func(p string) {
		if p == "b.txt" {
			os.Remove(filepath.Join(w.src, "b.txt")) // gone between the manifest and the fetch
		}
	}
	w.generation("S2")
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "still differs") {
		t.Fatalf("%+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(w.old, "a.txt")); string(b) != "A" {
		t.Errorf("what could be fetched is installed: %q", b)
	}
	w.onFile = nil
	w.generation("S3")
	if r := w.runs(); r[0].Verdict != state.VerdictInstalled {
		t.Errorf("the next generation, without b.txt, is clean: %+v", r[0])
	}
}

func TestAFileThatCannotBeWrittenMakesTheInstallAnError(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	w := installTreeWorld(t)
	w.put(w.src, "ro/b.txt", "B", time.Hour)
	os.MkdirAll(filepath.Join(w.old, "ro"), 0o755)
	os.Chmod(filepath.Join(w.src, "ro"), 0o555)
	os.Chmod(filepath.Join(w.old, "ro"), 0o555)
	defer os.Chmod(filepath.Join(w.old, "ro"), 0o755)
	defer os.Chmod(filepath.Join(w.src, "ro"), 0o755)
	w.generation("S2")
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "1 failed") {
		t.Fatalf("%+v", r)
	}
}

// The daemon's refusal says to run `hermes replicate sync ... --apply --large` by hand: for a service Hermes installs, that sync is the install
// (2026-10-23: it only compared, into Hermes's own copy, and Gitea's first copy to Prometheus was never installed). It still waits for what the
// daemon waits for: a running standby container.
func TestASyncByHandInstallsAFirstCopyOverTheBound(t *testing.T) {
	w := installTreeWorld(t)
	w.fb.Services[0].MaxBytes = 3
	w.put(w.src, "big.txt", "0123456789", time.Hour)
	w.generation("S2")
	if _, err := os.Stat(filepath.Join(w.old, "big.txt")); !os.IsNotExist(err) {
		t.Fatal("the daemon installs nothing over the bound")
	}
	if _, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true}); err == nil || !strings.Contains(err.Error(), "--large") {
		t.Errorf("without --large: %v", err)
	}
	running := true
	w.fb.Services[0].Install.InUse = func(context.Context) (bool, error) { return running, nil }
	if _, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true, Large: true}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("the standby container running: %v", err)
	}
	running = false
	run, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true, Large: true})
	if err != nil || run.Verdict != state.VerdictInstalled {
		t.Fatalf("%+v %v", run, err)
	}
	if b, _ := os.ReadFile(filepath.Join(w.old, "big.txt")); string(b) != "0123456789" {
		t.Errorf("installed: %q", b)
	}
	if _, err := os.Stat(filepath.Join(w.fb.Dir, "svc", "tree-data", "big.txt")); !os.IsNotExist(err) {
		t.Error("an install by hand goes into the standby, not into a comparison copy")
	}
}
