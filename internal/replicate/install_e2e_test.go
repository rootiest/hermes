// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// installWorld is the fallback after the cutover: Hermes installs into the standby path, and the old pull last wrote its stamp an hour ago.
func installWorld(t *testing.T) (*world, *replicate.StandbyInstall) {
	t.Helper()
	w := newWorld(t, manifest.ModeOn)
	w.install("S0")
	old := time.Now().Add(-time.Hour)
	os.Chtimes(w.installed, old, old)
	in := &replicate.StandbyInstall{}
	w.fb.Services[0].Install = in
	w.fb.Services[0].Every = time.Nanosecond // every generation, for the tests (the schedule spaces them out on the hosts)
	return w, in
}

func users(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM users`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// newGeneration changes the live data and has the owner snapshot it.
func (w *world) newGeneration(stamp string, stmts ...string) {
	w.t.Helper()
	exec(w.t, w.live, stmts...)
	w.setStamp(stamp)
	w.owner.Tick(bg)
}

func TestHermesInstallsANewGenerationIntoTheStandbyPath(t *testing.T) {
	w, _ := installWorld(t)
	os.WriteFile(w.standby+"-wal", []byte("old"), 0o644)
	os.WriteFile(w.standby+"-shm", []byte("old"), 0o644)
	os.Chmod(w.standby, 0o600)
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 3 {
		t.Fatalf("the standby copy is the new generation: %d users", n)
	}
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictInstalled || !strings.HasPrefix(r[0].Summary, "installed generation ") {
		t.Fatalf("%+v", r)
	}
	for _, ext := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(w.standby + ext); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the replaced copy's %s goes with it: %v", ext, err)
		}
	}
	if st, _ := os.Stat(w.standby); st.Mode().Perm() != 0o600 {
		t.Errorf("the standby file keeps its mode: %v", st.Mode())
	}
	if ents, _ := os.ReadDir(filepath.Dir(w.standby)); len(ents) != 1 {
		t.Errorf("nothing left beside it: %v", ents)
	}
	// the same data again: nothing to install
	w.newGeneration("S3")
	w.fb.Tick(bg)
	r = w.runs()
	if len(r) != 2 || r[0].Verdict != state.VerdictInstalled || !strings.HasPrefix(r[0].Summary, "unchanged") {
		t.Errorf("an unchanged copy is recorded as installed, unchanged: %+v", r[0])
	}
}

func TestNothingIsInstalledWhilePromotedOrWhileTheStandbyRuns(t *testing.T) {
	w, in := installWorld(t)
	promoted, used := true, false
	in.Promoted = func() bool { return promoted }
	in.InUse = func(context.Context) (bool, error) { return used, nil }
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 2 || len(w.runs()) != 0 {
		t.Fatalf("promoted: the standby copies serve, nothing is installed over them: %d %+v", n, w.runs())
	}
	promoted, used = false, true
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 2 || len(w.runs()) != 0 {
		t.Fatalf("the standby container runs: its copy is in use: %d %+v", n, w.runs())
	}
	used = false
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 3 {
		t.Errorf("the same generation is installed once the container stops: %d", n)
	}
}

func TestHermesDoesNotInstallBesideAnOldPullStillRunning(t *testing.T) {
	w, _ := installWorld(t)
	w.install("S1") // written just now
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.fb.Tick(bg)
	r := w.runs()
	if users(t, w.standby) != 2 || len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "still running") {
		t.Fatalf("refused, and said why: %+v", r)
	}
}

func TestALiveServiceIsStoppedAroundTheReplaceAndAlwaysStartedAgain(t *testing.T) {
	w, in := installWorld(t)
	var calls []string
	in.Stop = func(context.Context) error { calls = append(calls, "stop"); return nil }
	in.Start = func(context.Context) error { calls = append(calls, "start"); return nil }
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.fb.Tick(bg)
	if strings.Join(calls, ",") != "stop,start" || users(t, w.standby) != 3 {
		t.Fatalf("%v", calls)
	}
	// nothing changed: not stopped at all
	calls = nil
	w.newGeneration("S3")
	w.fb.Tick(bg)
	if len(calls) != 0 {
		t.Errorf("an unchanged copy does not stop the service: %v", calls)
	}
	// a replace that fails still starts the service again
	calls = nil
	in.Root = true
	w.fb.RootHash = func(context.Context, string) (string, error) { return "different", nil }
	w.fb.RootReplace = func(context.Context, string, string) error { return errors.New("helper failed") }
	w.newGeneration("S4", `INSERT INTO users VALUES (4,'d')`)
	w.fb.Tick(bg)
	r := w.runs()
	if strings.Join(calls, ",") != "stop,start" || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "helper failed") {
		t.Errorf("started again, and the failure recorded: %v %+v", calls, r[0])
	}
}

func TestALiveServiceIsNotStoppedForWhatMereUseChanges(t *testing.T) {
	w, in := installWorld(t)
	w.fb.Services[0].Subjects[0].InstallIgnore = []string{"sessions.tok", "usage"}
	stops := 0
	in.Stop = func(context.Context) error { stops++; return nil }
	in.Start = func(context.Context) error { return nil }
	step := func(name, stamp string, want int, stmts ...string) {
		t.Helper()
		stops = 0
		w.newGeneration(stamp, stmts...)
		w.fb.Tick(bg)
		if r := w.runs(); stops != want || r[0].Verdict != state.VerdictInstalled {
			t.Errorf("%s: %d stops, want %d: %+v", name, stops, want, r[0])
		}
	}
	step("a new table is a change", "S2", 1, `CREATE TABLE usage (k, n)`)
	step("only an ignored column", "S3", 0, `UPDATE sessions SET tok='used'`)
	step("only an ignored table", "S4", 0, `INSERT INTO usage VALUES ('a',1)`)
	step("a new row in the table of an ignored column", "S5", 1, `INSERT INTO sessions VALUES (2,'t2')`)
	step("a row removed from it", "S6", 1, `DELETE FROM sessions WHERE id=1`)
	step("another table", "S7", 1, `INSERT INTO users VALUES (3,'c')`)
	// a move's last copy is installed whatever changed
	stops = 0
	w.newGeneration("S8", `UPDATE sessions SET tok='again'`)
	if err := w.fb.InstallNow(bg, "svc", time.Time{}, replicate.TreeOptions{}); err != nil || stops != 1 {
		t.Errorf("InstallNow: %d stops, %v", stops, err)
	}
	// a copy in use that cannot be read is replaced
	os.WriteFile(w.standby, []byte("not a database"), 0o644)
	step("a broken copy", "S9", 1, `UPDATE sessions SET tok='more'`)
	// a copy nothing runs on is always brought up to date
	in.Stop, in.Start = nil, nil
	w.newGeneration("S10", `INSERT INTO usage VALUES ('b',1)`)
	w.fb.Tick(bg)
	if r := w.runs(); !strings.HasPrefix(r[0].Summary, "installed generation ") {
		t.Errorf("a stopped standby: %+v", r[0])
	}
}

func TestARootOwnedStandbyIsReadAndReplacedThroughTheHelper(t *testing.T) {
	w, in := installWorld(t)
	in.Root = true
	var replaced []string
	w.fb.RootHash = func(_ context.Context, p string) (string, error) { return "old-hash", nil }
	w.fb.RootReplace = func(_ context.Context, src, dst string) error {
		replaced = append(replaced, dst)
		return replicate.ReplaceFile(src, dst)
	}
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.fb.Tick(bg)
	if len(replaced) != 1 || replaced[0] != w.standby || users(t, w.standby) != 3 {
		t.Fatalf("%v", replaced)
	}
	// no helper configured: an error, never a silent skip
	w2, in2 := installWorld(t)
	in2.Root = true
	w2.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w2.fb.Tick(bg)
	if r := w2.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError {
		t.Errorf("%+v", r)
	}
}

func TestTheKillSwitchStopsInstalling(t *testing.T) {
	w, _ := installWorld(t)
	w.killed = true
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.fb.Tick(bg)
	if users(t, w.standby) != 2 || len(w.runs()) != 0 {
		t.Errorf("killed: nothing installed")
	}
	w.killed = false
	w.fb.Tick(bg)
	if users(t, w.standby) != 3 {
		t.Error("installed once the kill switch is gone")
	}
}

func TestReplaceFileCreatesAMissingStandby(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "src")
	os.WriteFile(src, []byte("data"), 0o600)
	dst := filepath.Join(d, "a", "b", "x.db")
	if err := replicate.ReplaceFile(src, dst); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dst)
	st, _ := os.Stat(dst)
	if string(b) != "data" || st.Mode().Perm() != 0o644 {
		t.Errorf("%q %v", b, st.Mode())
	}
	if err := replicate.ReplaceFile(filepath.Join(d, "missing"), dst); err == nil {
		t.Error("a missing source")
	}
	if b, _ := os.ReadFile(dst); string(b) != "data" {
		t.Error("a failed replace leaves the old copy")
	}
}

// docs/rollout/gitea-move.md P2, a planned move: the stopped home takes its last generation now (TakeNow), and the target installs it at once (InstallNow), only
// a generation taken after the stop, never while the copy runs here, with no wait for the schedule.
func TestAMovesLastCopyIsTakenAndInstalledNow(t *testing.T) {
	w, in := installWorld(t)
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	stopped := time.Now()
	if err := w.fb.InstallNow(bg, "svc", stopped, replicate.TreeOptions{}); err == nil || !strings.Contains(err.Error(), "not the last copy") {
		t.Fatalf("a generation from before the stop: %v", err)
	}
	exec(t, w.live, `INSERT INTO users VALUES (4,'d')`) // the last write before the home stopped
	idx, err := w.owner.TakeNow(bg, "svc")
	if err != nil || idx.TakenAt.Before(stopped) {
		t.Fatalf("taken now: %+v %v", idx, err)
	}
	if _, err := w.owner.TakeNow(bg, "nope"); err == nil {
		t.Error("a service the owner does not replicate")
	}
	running := true
	in.InUse = func(context.Context) (bool, error) { return running, nil }
	if err := w.fb.InstallNow(bg, "svc", stopped, replicate.TreeOptions{}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("the copy running here: %v", err)
	}
	running = false
	if err := w.fb.InstallNow(bg, "svc", stopped, replicate.TreeOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := users(t, w.standby); n != 4 {
		t.Errorf("the standby copy is the last generation: %d users", n)
	}
}

// Another process installing the same service (a move's last copy, a sync by hand) holds its install lock: the daemon installs nothing beside it,
// and tries again at its next run (found in review, 2026-10-24).
func TestTheDaemonInstallsNothingWhileAnotherInstallHoldsTheLock(t *testing.T) {
	w, _ := installWorld(t)
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	unlock, err := w.fb.InstallLockForTest(bg, "svc")
	if err != nil {
		t.Fatal(err)
	}
	w.fb.Tick(bg)
	if n := users(t, w.standby); n == 3 {
		t.Fatal("installed beside another install")
	}
	unlock()
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 3 {
		t.Errorf("installed once the lock is free: %d users", n)
	}
}

// A pair update's hold (hermes #310) stops every install of the service here until it ends or is cleared: the scheduled one and a move's alike.
// A hold past its time, or one that cannot be read, holds nothing.
func TestAHoldStopsTheInstallsUntilItEnds(t *testing.T) {
	w, in := installWorld(t)
	var calls []string
	in.Stop = func(context.Context) error { calls = append(calls, "stop"); return nil }
	in.Start = func(context.Context) error { calls = append(calls, "start"); return nil }
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	if err := replicate.SetHold(w.fb.Dir, "svc", "updating svc on a and b together", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if why, held := replicate.Held(w.fb.Dir, "svc", time.Now()); !held || !strings.Contains(why, "updating svc on a and b together") {
		t.Fatalf("held: %q %v", why, held)
	}
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 2 || len(calls) != 0 {
		t.Fatalf("held: nothing installed, the copy here not stopped: %d %v", n, calls)
	}
	if err := w.fb.InstallNow(bg, "svc", time.Time{}, replicate.TreeOptions{}); err == nil || !strings.Contains(err.Error(), "updating svc") {
		t.Errorf("a move's install is held too: %v", err)
	}
	if err := replicate.WaitInstalls(bg, w.fb.Dir, "svc", time.Second); err != nil {
		t.Errorf("no install runs: the wait ends at once: %v", err)
	}
	if err := replicate.ClearHold(w.fb.Dir, "svc"); err != nil {
		t.Fatal(err)
	}
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 3 {
		t.Fatalf("installed once the hold is cleared: %d users", n)
	}
	if err := replicate.ClearHold(w.fb.Dir, "svc"); err != nil {
		t.Errorf("clearing no hold: %v", err)
	}
	// one that has ended holds nothing, and neither does a broken file
	replicate.SetHold(w.fb.Dir, "svc", "old", time.Now().Add(-time.Minute))
	if _, held := replicate.Held(w.fb.Dir, "svc", time.Now()); held {
		t.Error("a hold past its time")
	}
	os.WriteFile(replicate.HoldPath(w.fb.Dir, "svc"), []byte("garbage\n"), 0o600)
	if _, held := replicate.Held(w.fb.Dir, "svc", time.Now()); held {
		t.Error("a broken hold file")
	}
}

// WaitInstalls waits for an install that holds the lock, and gives up after its wait.
func TestWaitInstallsWaitsForTheLock(t *testing.T) {
	w, _ := installWorld(t)
	unlock, err := w.fb.InstallLockForTest(bg, "svc")
	if err != nil {
		t.Fatal(err)
	}
	if err := replicate.WaitInstalls(bg, w.fb.Dir, "svc", 0); err == nil {
		t.Error("an install runs: no wait gives up at once")
	}
	go func() { time.Sleep(200 * time.Millisecond); unlock() }()
	if err := replicate.WaitInstalls(bg, w.fb.Dir, "svc", 5*time.Second); err != nil {
		t.Errorf("the install ends within the wait: %v", err)
	}
}
