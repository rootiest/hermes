// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

var ctx = context.Background()

func open(t *testing.T) (*DB, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sub", "state.db")
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d, p
}

func ts(sec int64) time.Time { return time.Unix(sec, 0).UTC() }

func TestOpenCreatesPrivateFileAndDirectory(t *testing.T) {
	_, p := open(t)
	for path, want := range map[string]os.FileMode{p: 0o600, filepath.Dir(p): 0o700} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", path, st, err, want)
		}
	}
}

func TestRecordAndReadBack(t *testing.T) {
	d, _ := open(t)
	in := Run{Task: "prune", Mode: "dry-run", Started: ts(1000), Finished: ts(1002), Status: StatusOK, Summary: "2 images", Objects: 2, Bytes: 4096, Manual: true,
		Items: []Item{{Kind: "image", ID: "sha256:aa", Reason: "dangling", Bytes: 1024, Outcome: ItemPlanned}, {Kind: "volume", ID: "v1", Reason: "stale", Outcome: ItemSkipped, Error: "in use"}}}
	id, err := d.RecordRun(ctx, in)
	if err != nil || id == 0 {
		t.Fatalf("record: %d %v", id, err)
	}
	got, err := d.Run(ctx, id)
	if err != nil || got == nil {
		t.Fatalf("run: %v %v", got, err)
	}
	in.ID = id
	if !reflect.DeepEqual(*got, in) {
		t.Errorf("round trip:\n got  %+v\n want %+v", *got, in)
	}
	if none, err := d.Run(ctx, id+99); err != nil || none != nil {
		t.Errorf("an unknown run is nil, not an error: %v %v", none, err)
	}
}

func TestRunsAndLast(t *testing.T) {
	d, _ := open(t)
	for i, task := range []string{"a", "b", "a", "a"} {
		if _, err := d.RecordRun(ctx, Run{Task: task, Mode: "on", Applied: true, Started: ts(int64(100 + i)), Finished: ts(int64(101 + i)), Status: StatusOK}); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := d.Runs(ctx, "a", 2)
	if len(a) != 2 || a[0].Started != ts(103) || a[1].Started != ts(102) {
		t.Errorf("newest first, limited: %+v", a)
	}
	if all, _ := d.Runs(ctx, "", 10); len(all) != 4 {
		t.Errorf("all tasks: %d", len(all))
	}
	if last, _ := d.Last(ctx, "b"); last == nil || last.Started != ts(101) || !last.Applied {
		t.Errorf("last b: %+v", last)
	}
	if last, err := d.Last(ctx, "nothing"); last != nil || err != nil {
		t.Errorf("a task that never ran: %v %v", last, err)
	}
}

func TestPruneDropsOldRunsAndTheirItems(t *testing.T) {
	d, _ := open(t)
	old, _ := d.RecordRun(ctx, Run{Task: "t", Mode: "on", Started: ts(10), Finished: ts(11), Status: StatusOK, Items: []Item{{Kind: "image", ID: "x", Outcome: ItemDone}}})
	keep, _ := d.RecordRun(ctx, Run{Task: "t", Mode: "on", Started: ts(500), Finished: ts(501), Status: StatusOK, Items: []Item{{Kind: "image", ID: "y", Outcome: ItemDone}}})
	n, err := d.Prune(ctx, ts(100))
	if err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if r, _ := d.Run(ctx, old); r != nil {
		t.Error("the old run should be gone")
	}
	if r, _ := d.Run(ctx, keep); r == nil || len(r.Items) != 1 {
		t.Errorf("the recent run and its item stay: %+v", r)
	}
	var orphans int
	d.db.QueryRow(`SELECT COUNT(*) FROM task_items WHERE run_id = ?`, old).Scan(&orphans)
	if orphans != 0 {
		t.Errorf("%d orphaned items", orphans)
	}
}

func TestReopenKeepsDataAndDoesNotRemigrate(t *testing.T) {
	d, p := open(t)
	d.RecordRun(ctx, Run{Task: "t", Mode: "on", Started: ts(1), Finished: ts(2), Status: StatusOK})
	d.Close()
	d2, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if r, _ := d2.Runs(ctx, "t", 5); len(r) != 1 {
		t.Errorf("data lost on reopen: %+v", r)
	}
}

func TestNewerSchemaIsRefusedAndLeftAlone(t *testing.T) {
	d, p := open(t)
	if _, err := d.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := Open(p); !errors.Is(err, ErrNewer) {
		t.Fatalf("want ErrNewer, got %v", err)
	}
}

func TestTwoHandlesWriteAtOnce(t *testing.T) {
	// The daemon and `hermes tasks run` open the same file.
	_, p := open(t)
	a, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	done := make(chan error, 2)
	for _, d := range []*DB{a, b} {
		go func() {
			for i := 0; i < 50; i++ {
				if _, err := d.RecordRun(ctx, Run{Task: "t", Mode: "on", Started: ts(int64(i)), Finished: ts(int64(i)), Status: StatusOK}); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if r, _ := a.Runs(ctx, "t", 500); len(r) != 100 {
		t.Errorf("want 100 runs, got %d", len(r))
	}
}

func TestGuardRoundTrip(t *testing.T) {
	d, _ := open(t)
	if g, err := d.GetGuard(ctx, "disk-guard"); g != nil || err != nil {
		t.Fatalf("not tripped: %v %v", g, err)
	}
	in := Guard{Task: "disk-guard", Tripped: ts(5000), Stopped: []string{"act-runner-runner-1", "act-runner-org-runner-1"}, FreeBytes: 5 << 30}
	if err := d.SetGuard(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetGuard(ctx, "disk-guard")
	if err != nil || got == nil || !reflect.DeepEqual(*got, in) {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	in.Stopped, in.FreeBytes = []string{"one"}, 1
	if err := d.SetGuard(ctx, in); err != nil { // replaces
		t.Fatal(err)
	}
	if got, _ = d.GetGuard(ctx, "disk-guard"); len(got.Stopped) != 1 || got.FreeBytes != 1 {
		t.Errorf("replaced: %+v", got)
	}
	if err := d.ClearGuard(ctx, "disk-guard"); err != nil {
		t.Fatal(err)
	}
	if got, _ = d.GetGuard(ctx, "disk-guard"); got != nil {
		t.Errorf("cleared: %+v", got)
	}
	if err := d.ClearGuard(ctx, "never-tripped"); err != nil {
		t.Errorf("clearing what is not there is fine: %v", err)
	}
}

func TestMigrationFromTheFirstSchemaKeepsRuns(t *testing.T) {
	// A database written by M2a (schema 1) must upgrade in place and keep its history.
	p := filepath.Join(t.TempDir(), "state.db")
	old, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	old.RecordRun(ctx, Run{Task: "t", Mode: "on", Started: ts(1), Finished: ts(2), Status: StatusOK})
	old.db.Exec(`DROP TABLE guard`)
	old.db.Exec(`DROP TABLE jobs`)
	old.db.Exec(`DROP TABLE replica_diffs`)
	old.db.Exec(`DROP TABLE replica_runs`)
	old.db.Exec(`DROP TABLE icon_upstream`)
	old.db.Exec(`DROP TABLE icon_records`)
	old.db.Exec(`DROP TABLE action_nonces`) // a later migration's tables are not in the database being simulated
	old.db.Exec(`DROP TABLE placement`)
	old.db.Exec(`DROP TABLE promoted_markers`)
	old.db.Exec(`DROP TABLE failover_shadow`)
	old.db.Exec(`DROP TABLE failover_events`)
	old.db.Exec(`DROP TABLE failover_plans`)
	old.db.Exec(`DROP TABLE notify_attempts`)
	old.db.Exec(`DROP TABLE notify_messages`)
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 1`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer d.Close()
	if r, _ := d.Runs(ctx, "t", 5); len(r) != 1 {
		t.Errorf("history kept: %+v", r)
	}
	if err := d.SetGuard(ctx, Guard{Task: "g", Tripped: ts(1)}); err != nil {
		t.Errorf("the guard table exists after the upgrade: %v", err)
	}
}

func TestJobs(t *testing.T) {
	d, _ := open(t)
	if j, err := d.Job(ctx, "caddy-sync"); j != nil || err != nil {
		t.Fatalf("unknown job: %v %v", j, err)
	}
	// The daemon notes a job exists before it has ever run.
	if err := d.SeenJob(ctx, "caddy-sync", ts(1000)); err != nil {
		t.Fatal(err)
	}
	j, _ := d.Job(ctx, "caddy-sync")
	if j == nil || j.FirstSeen != ts(1000) || !j.LastFinished.IsZero() || !j.LastOK.IsZero() || j.Runs != 0 {
		t.Fatalf("seen, never run: %+v", j)
	}
	// Seeing it again changes nothing.
	d.SeenJob(ctx, "caddy-sync", ts(5000))
	if j, _ = d.Job(ctx, "caddy-sync"); j.FirstSeen != ts(1000) {
		t.Errorf("first_seen must not move: %+v", j)
	}
	// A successful run, then a failing one: the last success stays.
	if err := d.RecordJob(ctx, "caddy-sync", ts(2000), ts(2003), 0); err != nil {
		t.Fatal(err)
	}
	d.RecordJob(ctx, "caddy-sync", ts(3000), ts(3001), 3)
	j, _ = d.Job(ctx, "caddy-sync")
	if j.LastStarted != ts(3000) || j.LastFinished != ts(3001) || j.LastExit != 3 || j.LastOK != ts(2003) || j.Runs != 2 || j.FirstSeen != ts(1000) {
		t.Errorf("after a failure the last success is kept: %+v", j)
	}
	d.RecordJob(ctx, "caddy-sync", ts(4000), ts(4002), 0)
	if j, _ = d.Job(ctx, "caddy-sync"); j.LastExit != 0 || j.LastOK != ts(4002) || j.Runs != 3 {
		t.Errorf("a success: %+v", j)
	}
	// A run of a job nobody listed creates it, with its own first sighting.
	d.RecordJob(ctx, "new-job", ts(100), ts(101), 0)
	all, err := d.Jobs(ctx)
	if err != nil || len(all) != 2 || all[0].Name != "caddy-sync" || all[1].Name != "new-job" || all[1].FirstSeen != ts(100) {
		t.Errorf("jobs: %+v %v", all, err)
	}
}

func TestMigrationFromSchemaTwoKeepsGuardAndRuns(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	old, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	old.RecordRun(ctx, Run{Task: "t", Mode: "on", Started: ts(1), Finished: ts(2), Status: StatusOK})
	old.SetGuard(ctx, Guard{Task: "g", Tripped: ts(5), Stopped: []string{"x"}})
	old.db.Exec(`DROP TABLE jobs`)
	old.db.Exec(`DROP TABLE replica_diffs`)
	old.db.Exec(`DROP TABLE replica_runs`)
	old.db.Exec(`DROP TABLE icon_upstream`)
	old.db.Exec(`DROP TABLE icon_records`)
	old.db.Exec(`DROP TABLE action_nonces`) // a later migration's tables are not in the database being simulated
	old.db.Exec(`DROP TABLE placement`)
	old.db.Exec(`DROP TABLE promoted_markers`)
	old.db.Exec(`DROP TABLE failover_shadow`)
	old.db.Exec(`DROP TABLE failover_events`)
	old.db.Exec(`DROP TABLE failover_plans`)
	old.db.Exec(`DROP TABLE notify_attempts`)
	old.db.Exec(`DROP TABLE notify_messages`)
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 2`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer d.Close()
	if r, _ := d.Runs(ctx, "t", 5); len(r) != 1 {
		t.Errorf("runs kept: %+v", r)
	}
	if g, _ := d.GetGuard(ctx, "g"); g == nil || len(g.Stopped) != 1 {
		t.Errorf("guard kept: %+v", g)
	}
	if err := d.SeenJob(ctx, "j", ts(1)); err != nil {
		t.Errorf("the jobs table exists after the upgrade: %v", err)
	}
}

func TestMigrationFromSchemaThreeAddsTheIconTablesAndKeepsJobs(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	old, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	old.RecordJob(ctx, "caddy-sync", ts(1), ts(2), 0)
	old.db.Exec(`DROP TABLE replica_diffs`)
	old.db.Exec(`DROP TABLE replica_runs`)
	old.db.Exec(`DROP TABLE icon_upstream`)
	old.db.Exec(`DROP TABLE icon_records`)
	old.db.Exec(`DROP TABLE action_nonces`) // a later migration's tables are not in the database being simulated
	old.db.Exec(`DROP TABLE placement`)
	old.db.Exec(`DROP TABLE promoted_markers`)
	old.db.Exec(`DROP TABLE failover_shadow`)
	old.db.Exec(`DROP TABLE failover_events`)
	old.db.Exec(`DROP TABLE failover_plans`)
	old.db.Exec(`DROP TABLE notify_attempts`)
	old.db.Exec(`DROP TABLE notify_messages`)
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 3`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer d.Close()
	if j, _ := d.Job(ctx, "caddy-sync"); j == nil || j.Runs != 1 {
		t.Errorf("jobs kept: %+v", j)
	}
	if err := d.PutIconRecord(ctx, IconRecord{Service: "s", Source: "color/x.svg", SHA256: "ab", DeployedAt: ts(5)}); err != nil {
		t.Errorf("the icon tables exist after the upgrade: %v", err)
	}
}

func TestUpstreamCache(t *testing.T) {
	d, _ := open(t)
	if u, err := d.Upstream(ctx, "color/a.svg"); u != nil || err != nil {
		t.Fatalf("never fetched: %+v %v", u, err)
	}
	a := Upstream{Source: "color/a.svg", SHA256: "aa", Commit: "c1", CommitDate: ts(100), CommitMsg: "feat: a", FetchedAt: ts(200)}
	if err := d.SetUpstream(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.Upstream(ctx, "color/a.svg"); got == nil || *got != a {
		t.Errorf("round trip: %+v want %+v", got, a)
	}
	// Found gone: what was known stays, the first time sticks, and a new fetch clears it.
	d.MarkUpstreamMissing(ctx, "color/a.svg", ts(300))
	d.MarkUpstreamMissing(ctx, "color/a.svg", ts(400))
	got, _ := d.Upstream(ctx, "color/a.svg")
	if got.MissingSince != ts(300) || got.SHA256 != "aa" || got.FetchedAt != ts(400) {
		t.Errorf("missing: %+v", got)
	}
	a.FetchedAt, a.SHA256 = ts(500), "bb"
	d.SetUpstream(ctx, a)
	if got, _ := d.Upstream(ctx, "color/a.svg"); !got.MissingSince.IsZero() || got.SHA256 != "bb" {
		t.Errorf("fetched again: %+v", got)
	}
	// Never fetched and already gone.
	d.MarkUpstreamMissing(ctx, "color/z.svg", ts(600))
	if got, _ := d.Upstream(ctx, "color/z.svg"); got == nil || got.MissingSince != ts(600) || got.SHA256 != "" {
		t.Errorf("gone from the start: %+v", got)
	}
	if all, _ := d.Upstreams(ctx); len(all) != 2 || all[0].Source != "color/a.svg" || all[1].Source != "color/z.svg" {
		t.Errorf("all: %+v", all)
	}
}

func TestIconRecords(t *testing.T) {
	d, _ := open(t)
	if r, err := d.IconRecord(ctx, "files", "color/rootiest-files.svg"); r != nil || err != nil {
		t.Fatalf("no record: %+v %v", r, err)
	}
	r := IconRecord{Service: "files", Source: "color/rootiest-files.svg", SHA256: "aa", SourceCommit: "c1", DeployedAt: ts(10), Note: "set in the UI"}
	d.PutIconRecord(ctx, r)
	d.PutIconRecord(ctx, IconRecord{Service: "files", Source: "color/rootiest-files-2.svg", SHA256: "cc", DeployedAt: ts(11)})
	if got, _ := d.IconRecord(ctx, "files", r.Source); got == nil || *got != r {
		t.Errorf("round trip: %+v", got)
	}
	r.SHA256, r.SourceCommit, r.DeployedAt = "bb", "c2", ts(20)
	d.PutIconRecord(ctx, r)
	if got, _ := d.IconRecord(ctx, "files", r.Source); got.SHA256 != "bb" || got.SourceCommit != "c2" || got.DeployedAt != ts(20) {
		t.Errorf("replaced: %+v", got)
	}
	if all, _ := d.IconRecords(ctx); len(all) != 2 || all[0].Source != "color/rootiest-files-2.svg" || all[1].SHA256 != "bb" {
		t.Errorf("all: %+v", all)
	}
}

func TestMigrationFromSchemaFourAddsTheReplicaTablesAndKeepsIconRecords(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	old, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	old.PutIconRecord(ctx, IconRecord{Service: "s", Source: "color/x.svg", SHA256: "ab", DeployedAt: ts(5)})
	old.db.Exec(`DROP TABLE replica_diffs`)
	old.db.Exec(`DROP TABLE replica_runs`)
	old.db.Exec(`DROP TABLE action_nonces`) // a later migration's tables are not in the database being simulated
	old.db.Exec(`DROP TABLE placement`)
	old.db.Exec(`DROP TABLE promoted_markers`)
	old.db.Exec(`DROP TABLE failover_shadow`)
	old.db.Exec(`DROP TABLE failover_events`)
	old.db.Exec(`DROP TABLE failover_plans`)
	old.db.Exec(`DROP TABLE notify_attempts`)
	old.db.Exec(`DROP TABLE notify_messages`)
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 4`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer d.Close()
	if r, _ := d.IconRecord(ctx, "s", "color/x.svg"); r == nil {
		t.Error("the icon records, which cannot be recreated, survive the upgrade")
	}
	if _, err := d.RecordReplicaRun(ctx, ReplicaRun{Service: "s", Subject: "x.db", Kind: "sqlite", Started: ts(1), Finished: ts(2), Verdict: VerdictMatch}); err != nil {
		t.Errorf("the replica tables exist after the upgrade: %v", err)
	}
}

func TestReplicaRunsRoundTripWithTheirDiffs(t *testing.T) {
	d, _ := open(t)
	a := ReplicaRun{Service: "gitea", Subject: "gitea.db", Kind: "sqlite", Started: ts(100), Finished: ts(103), Verdict: VerdictMismatch, Summary: "2 tables differ", Files: 0, Bytes: 7,
		Diffs: []ReplicaDiff{{"action_run", "rows", "5 rows against 6"}, {"user", "rows", "differs"}}}
	b := ReplicaRun{Service: "gitea", Subject: "gitea.db", Kind: "sqlite", Started: ts(200), Finished: ts(201), Verdict: VerdictMatch}
	c := ReplicaRun{Service: "gitea", Subject: "data", Kind: "files", Started: ts(150), Finished: ts(160), Verdict: VerdictExplained, Files: 10354, Bytes: 6 << 30}
	o := ReplicaRun{Service: "memos", Subject: "memos.db", Kind: "sqlite", Started: ts(150), Finished: ts(151), Verdict: VerdictMatch}
	for _, r := range []ReplicaRun{a, b, c, o} {
		if _, err := d.RecordReplicaRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.ReplicaRuns(ctx, "gitea", "", ts(0), 10)
	if err != nil || len(got) != 3 || got[0].Verdict != VerdictMatch || got[1].Subject != "data" || got[2].Verdict != VerdictMismatch {
		t.Fatalf("newest first, only this service: %+v %v", got, err)
	}
	if len(got[2].Diffs) != 2 || got[2].Diffs[0].What != "action_run" || got[2].Diffs[1].What != "user" || got[2].Summary != "2 tables differ" || got[2].Bytes != 7 {
		t.Errorf("the diffs come back in order: %+v", got[2])
	}
	if got[1].Files != 10354 || got[1].Bytes != 6<<30 {
		t.Errorf("a big tree: %+v", got[1])
	}
	if only, _ := d.ReplicaRuns(ctx, "gitea", "gitea.db", ts(0), 10); len(only) != 2 {
		t.Errorf("one subject: %+v", only)
	}
	if recent, _ := d.ReplicaRuns(ctx, "gitea", "", ts(120), 10); len(recent) != 2 {
		t.Errorf("since: %+v", recent)
	}
	if one, _ := d.ReplicaRuns(ctx, "gitea", "", ts(0), 1); len(one) != 1 || one[0].Verdict != VerdictMatch {
		t.Errorf("limit: %+v", one)
	}
	// Deleting a run takes its diffs with it.
	if n, err := d.PruneReplicaRuns(ctx, ts(120)); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	var left int
	d.db.QueryRow(`SELECT count(*) FROM replica_diffs`).Scan(&left)
	if left != 0 {
		t.Errorf("the pruned run's diffs are gone: %d", left)
	}
}

func TestReplicaStatsPerSubject(t *testing.T) {
	d, _ := open(t)
	add := func(svc, sub, kind, verdict string, at int64) {
		if _, err := d.RecordReplicaRun(ctx, ReplicaRun{Service: svc, Subject: sub, Kind: kind, Started: ts(at), Finished: ts(at + 1), Verdict: verdict}); err != nil {
			t.Fatal(err)
		}
	}
	add("gitea", "gitea.db", "sqlite", VerdictMatch, 100)
	add("gitea", "gitea.db", "sqlite", VerdictExplained, 200)
	add("gitea", "gitea.db", "sqlite", VerdictMismatch, 300)
	add("gitea", "gitea.db", "sqlite", VerdictError, 400)
	add("gitea", "gitea.db", "sqlite", VerdictMatch, 500)
	add("memos", "memos.db", "sqlite", VerdictMatch, 100)
	add("gitea", "data", "files", VerdictMatch, 50)
	st, err := d.ReplicaStats(ctx, ts(60), ts(60))
	if err != nil || len(st) != 2 {
		t.Fatalf("stats (the run before the window is not counted): %+v %v", st, err)
	}
	g := st[0]
	if g.Service != "gitea" || g.Subject != "gitea.db" || g.Kind != "sqlite" || g.Runs != 5 || g.Matches != 2 || g.Explained != 1 || g.Mismatches != 1 || g.Errors != 1 {
		t.Errorf("counts: %+v", g)
	}
	if !g.First.Equal(ts(100)) || !g.Last.Equal(ts(500)) || !g.LastMismatch.Equal(ts(300)) || g.LastVerdict != VerdictMatch {
		t.Errorf("times: %+v", g)
	}
	if g.Transient != 1 || !g.LastLasting.IsZero() {
		t.Errorf("the mismatch at 300 went away at 500 (an error between does not settle it): %+v", g)
	}
	if m := st[1]; m.Service != "memos" || !m.LastMismatch.IsZero() || m.Matches != 1 || m.Transient != 0 || !m.LastLasting.IsZero() {
		t.Errorf("a subject with no mismatch: %+v", m)
	}
	if all, _ := d.ReplicaStats(ctx, ts(0), ts(0)); len(all) != 3 {
		t.Errorf("all subjects: %+v", all)
	}
}

// A mismatch is transient when the next comparison of the same subject (errors do not count) is a match, explained or installed; otherwise it is lasting.
func TestReplicaStatsTellTransientMismatchesFromLastingOnes(t *testing.T) {
	d, _ := open(t)
	add := func(sub, verdict string, at int64) {
		if _, err := d.RecordReplicaRun(ctx, ReplicaRun{Service: "svc", Subject: sub, Kind: "sqlite", Started: ts(at), Finished: ts(at + 1), Verdict: verdict}); err != nil {
			t.Fatal(err)
		}
	}
	// settled: match, mismatch, match
	add("a", VerdictMatch, 100)
	add("a", VerdictMismatch, 200)
	add("a", VerdictMatch, 300)
	// two mismatches in a row, then a match: the first never went away on its own, the second did
	add("b", VerdictMismatch, 100)
	add("b", VerdictMismatch, 200)
	add("b", VerdictMatch, 300)
	// the latest comparison is a mismatch with nothing after it yet
	add("c", VerdictMatch, 100)
	add("c", VerdictMismatch, 200)
	// a mismatch followed only by errors has not gone away
	add("d", VerdictMismatch, 100)
	add("d", VerdictError, 200)
	add("d", VerdictError, 300)
	// explained and installed settle a mismatch too
	add("e", VerdictMismatch, 100)
	add("e", VerdictExplained, 200)
	add("e", VerdictMismatch, 300)
	add("e", VerdictInstalled, 400)
	st, err := d.ReplicaStats(ctx, ts(0), ts(0))
	if err != nil || len(st) != 5 {
		t.Fatalf("%+v %v", st, err)
	}
	want := map[string]struct {
		transient int
		lasting   int64 // 0: none
	}{"a": {1, 0}, "b": {1, 100}, "c": {0, 200}, "d": {0, 100}, "e": {2, 0}}
	for _, s := range st {
		w := want[s.Subject]
		if s.Transient != w.transient || (w.lasting == 0) != s.LastLasting.IsZero() || (w.lasting != 0 && !s.LastLasting.Equal(ts(w.lasting))) {
			t.Errorf("%s: transient %d (want %d), last lasting %v (want %d)", s.Subject, s.Transient, w.transient, s.LastLasting, w.lasting)
		}
	}
}

// The recent counts are the comparison's behaviour from a time on: a transient mismatch counts there when the mismatch itself was recent.
func TestReplicaStatsCountRecentRunsAndTransientMismatches(t *testing.T) {
	d, _ := open(t)
	add := func(verdict string, at int64) {
		if _, err := d.RecordReplicaRun(ctx, ReplicaRun{Service: "svc", Subject: "x", Kind: "sqlite", Started: ts(at), Finished: ts(at + 1), Verdict: verdict}); err != nil {
			t.Fatal(err)
		}
	}
	add(VerdictMatch, 100)
	add(VerdictMismatch, 200) // old, and went away
	add(VerdictMatch, 300)
	add(VerdictMismatch, 400) // recent, and went away
	add(VerdictMatch, 500)
	add(VerdictMismatch, 600) // recent, and went away
	add(VerdictMatch, 700)
	st, err := d.ReplicaStats(ctx, ts(0), ts(350))
	if err != nil || len(st) != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	if s := st[0]; s.Runs != 7 || s.Transient != 3 || s.RecentRuns != 4 || s.RecentTransient != 2 {
		t.Errorf("all 7 runs and 3 transient mismatches; from 350 on 4 runs (500, 600, 700 and the one at 400) and the 2 that started at 400 and 600: %+v", s)
	}
}
