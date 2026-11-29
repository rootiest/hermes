// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var t0 = time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)

func ago2(d time.Duration) time.Time { return t0.Add(-d) }

func newObs(t *testing.T, watches ...Watch) (*Observer, *state.DB) {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Observer{State: db, Watches: watches, Now: func() time.Time { return t0 }}, db
}

func status(t *testing.T, o *Observer, name string) Status {
	t.Helper()
	sts, err := o.Statuses(bg)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sts {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no status for %s", name)
	return Status{}
}

func TestVerdictsForAWrappedJob(t *testing.T) {
	w := Watch{Name: "caddy-sync", MaxAge: 15 * time.Minute}
	o, db := newObs(t, w)

	// Just listed, never run: waiting, silent, for as long as max_age.
	o.Start(bg)
	if s := status(t, o, "caddy-sync"); s.State != StateWaiting || s.Line != "" {
		t.Errorf("never run, just seen: %+v", s)
	}
	if len(o.Problems(bg)) != 0 {
		t.Errorf("no line while waiting: %v", o.Problems(bg))
	}
	// Seen long ago and never run: stale, and the line says since when.
	db.SeenJob(bg, "old", ago2(3*time.Hour))
	o2 := &Observer{State: db, Watches: []Watch{{Name: "old", MaxAge: 15 * time.Minute}}, Now: o.Now}
	if s := status(t, o2, "old"); s.State != StateStale || !strings.Contains(s.Line, "task old stale: not seen to run since Hermes began watching it 3 h ago (expected within 15m)") {
		t.Errorf("never ran for longer than max_age: %+v", s)
	}

	// Ran successfully 5 minutes ago: ok.
	db.RecordJob(bg, "caddy-sync", ago2(5*time.Minute+2*time.Second), ago2(5*time.Minute), 0)
	if s := status(t, o, "caddy-sync"); s.State != StateOK || s.Line != "" || s.LastExit == nil || *s.LastExit != 0 || !s.LastOK.Equal(ago2(5*time.Minute)) {
		t.Errorf("ok: %+v", s)
	}
	// Last success too old: stale, with how long.
	db.RecordJob(bg, "caddy-sync", ago2(3*24*time.Hour+time.Second), ago2(3*24*time.Hour), 0)
	if s := status(t, o, "caddy-sync"); s.State != StateStale || s.Line != "task caddy-sync stale: last ok 3 d ago, expected within 15m" {
		t.Errorf("stale: %+v", s)
	}
	// A failing run: failed, with the exit code, the time, and when it last worked.
	db.RecordJob(bg, "caddy-sync", ago2(10*time.Minute+time.Second), ago2(10*time.Minute), 3)
	s := status(t, o, "caddy-sync")
	if s.State != StateFailed || s.Line != "task caddy-sync failed (exit 3, 2026-10-17 11:50 UTC): last ok 3 d ago" || s.LastExit == nil || *s.LastExit != 3 {
		t.Errorf("failed: %+v", s)
	}
	// A job that has only ever failed.
	db.RecordJob(bg, "never-ok", ago2(time.Hour), ago2(time.Hour), 1)
	o3 := &Observer{State: db, Watches: []Watch{{Name: "never-ok", MaxAge: time.Hour}}, Now: o.Now}
	if s := status(t, o3, "never-ok"); s.State != StateFailed || !strings.Contains(s.Line, "it has not succeeded since Hermes began watching it") {
		t.Errorf("only ever failed: %+v", s)
	}
	// It works again: the line goes.
	db.RecordJob(bg, "caddy-sync", ago2(time.Minute), ago2(time.Minute), 0)
	if s := status(t, o, "caddy-sync"); s.State != StateOK || s.Line != "" {
		t.Errorf("recovered: %+v", s)
	}
}

func TestAQuietJobIsReportedOnlyWhenItHasNotSucceededWithinMaxAge(t *testing.T) {
	o, db := newObs(t, Watch{Name: "mullvad-sign", MaxAge: 3 * time.Hour, Quiet: true})
	loud := &Observer{State: db, Watches: []Watch{{Name: "mullvad-sign", MaxAge: 3 * time.Hour}}, Now: o.Now}

	// It succeeded 1 h ago and failed 5 minutes ago: the script has pushed its own alert, so no second line, but the state says failed.
	db.RecordJob(bg, "mullvad-sign", ago2(time.Hour+time.Second), ago2(time.Hour), 0)
	db.RecordJob(bg, "mullvad-sign", ago2(5*time.Minute+time.Second), ago2(5*time.Minute), 1)
	if s := status(t, o, "mullvad-sign"); s.State != StateFailed || s.Line != "" || s.LastExit == nil || *s.LastExit != 1 {
		t.Errorf("quiet, failed within max_age: %+v", s)
	}
	if got := status(t, loud, "mullvad-sign"); got.Line == "" {
		t.Errorf("the same history is a line for a job that alerts: %+v", got)
	}
	// It has been failing for longer than max_age: now it is a problem, said as a failure.
	db.RecordJob(bg, "mullvad-sign", ago2(3*time.Hour+time.Minute+time.Second), ago2(3*time.Hour+time.Minute), 0)
	db.RecordJob(bg, "mullvad-sign", ago2(2*time.Minute+time.Second), ago2(2*time.Minute), 1)
	if s := status(t, o, "mullvad-sign"); s.State != StateFailed || !strings.HasPrefix(s.Line, "task mullvad-sign failed (exit 1,") {
		t.Errorf("quiet, failing for longer than max_age: %+v", s)
	}
	// It has only ever failed: reported at once, there is no success to be patient about.
	db.RecordJob(bg, "new", ago2(time.Minute), ago2(time.Minute), 2)
	o2 := &Observer{State: db, Watches: []Watch{{Name: "new", MaxAge: time.Hour, Quiet: true}}, Now: o.Now}
	if s := status(t, o2, "new"); s.Line == "" {
		t.Errorf("quiet, never succeeded: %+v", s)
	}
	// Not running at all is always reported, quiet or not.
	db.RecordJob(bg, "gone", ago2(9*time.Hour), ago2(9*time.Hour), 0)
	o3 := &Observer{State: db, Watches: []Watch{{Name: "gone", MaxAge: time.Hour, Quiet: true}}, Now: o.Now}
	if s := status(t, o3, "gone"); s.State != StateStale || s.Line == "" {
		t.Errorf("quiet, stopped running: %+v", s)
	}
}

func TestTheBoundaryIsMaxAge(t *testing.T) {
	o, db := newObs(t, Watch{Name: "j", MaxAge: time.Hour})
	db.RecordJob(bg, "j", ago2(time.Hour), ago2(time.Hour), 0) // exactly max_age: not yet stale
	if s := status(t, o, "j"); s.State != StateOK {
		t.Errorf("at max_age: %+v", s)
	}
	db.RecordJob(bg, "j", ago2(time.Hour+time.Second), ago2(time.Hour+time.Second), 0)
	if s := status(t, o, "j"); s.State != StateStale {
		t.Errorf("a second over: %+v", s)
	}
}

func TestArtifactJobs(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "reports", "git.json")
	os.MkdirAll(filepath.Dir(file), 0o755)
	w := Watch{Name: "restic", MaxAge: 7 * time.Hour, Artifact: file}
	o, _ := newObs(t, w)
	// The file is not there: stale at once, naming it.
	if s := status(t, o, "restic"); s.State != StateStale || !strings.Contains(s.Line, "task restic stale: "+file+" is not there (expected written within 7h)") {
		t.Errorf("missing: %+v", s)
	}
	mtime := ago2(2 * time.Hour)
	o.Stat = func(string) (time.Time, error) { return mtime, nil }
	if s := status(t, o, "restic"); s.State != StateOK || s.Line != "" || !s.LastOK.Equal(mtime) || s.LastExit != nil {
		t.Errorf("fresh file: %+v", s)
	}
	mtime = ago2(30 * time.Hour)
	if s := status(t, o, "restic"); s.State != StateStale || !strings.Contains(s.Line, file+" last written 30 h ago, expected within 7h") {
		t.Errorf("old file: %+v", s)
	}
	// With the real stat, a file written just now (relative to the real clock) is fine.
	o.Stat, o.Now = nil, nil
	os.WriteFile(file, []byte("{}"), 0o644)
	if s := status(t, o, "restic"); s.State != StateOK {
		t.Errorf("a real fresh file: %+v", s)
	}
}

func TestStartNotesWrappedJobsOnlyAndKeepsAnExistingFirstSeen(t *testing.T) {
	o, db := newObs(t, Watch{Name: "a", MaxAge: time.Hour}, Watch{Name: "b", MaxAge: time.Hour, Artifact: "/x/y"})
	db.SeenJob(bg, "a", ago2(5*time.Hour))
	o.Start(bg)
	if j, _ := db.Job(bg, "a"); j == nil || !j.FirstSeen.Equal(ago2(5*time.Hour)) {
		t.Errorf("an existing first sighting stays: %+v", j)
	}
	if j, _ := db.Job(bg, "b"); j != nil {
		t.Errorf("an artifact job needs no record: %+v", j)
	}
}

func TestProblemsAreSortedAndADeadDatabaseIsReported(t *testing.T) {
	o, db := newObs(t, Watch{Name: "zeta", MaxAge: time.Hour}, Watch{Name: "alpha", MaxAge: time.Hour})
	db.RecordJob(bg, "zeta", ago2(5*time.Hour), ago2(5*time.Hour), 0)
	db.RecordJob(bg, "alpha", ago2(5*time.Hour), ago2(5*time.Hour), 2)
	lines := o.Problems(bg)
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "task alpha failed") || !strings.HasPrefix(lines[1], "task zeta stale") {
		t.Errorf("%v", lines)
	}
	db.Close()
	if lines = o.Problems(bg); len(lines) != 1 || !strings.Contains(lines[0], "task jobs cannot read the state database") {
		t.Errorf("a database that cannot be read says so: %v", lines)
	}
}

func TestWatchesFromTheManifest(t *testing.T) {
	no := false
	h := manifest.Host{Jobs: map[string]manifest.Job{
		"b-job": {MaxAge: "15m"},
		"a-job": {MaxAge: "7h", Artifact: "docker/restic/stage/reports/git.json"},
		"c-job": {MaxAge: "1h", Artifact: "/var/log/c.log"},
		"d-job": {MaxAge: "3h", Alert: &no},
	}}
	ws, err := WatchesFor(h, "/home/u")
	if err != nil || len(ws) != 4 || ws[0].Name != "a-job" || ws[1].Name != "b-job" || ws[2].Name != "c-job" || ws[3].Name != "d-job" {
		t.Fatalf("%+v %v", ws, err)
	}
	if ws[0].MaxAge != 7*time.Hour || ws[0].Artifact != "/home/u/docker/restic/stage/reports/git.json" || ws[1].Artifact != "" || ws[2].Artifact != "/var/log/c.log" || ws[0].Quiet || ws[1].Quiet || !ws[3].Quiet {
		t.Errorf("%+v", ws)
	}
	if _, err := WatchesFor(manifest.Host{Jobs: map[string]manifest.Job{"x": {MaxAge: "soon"}}}, "/h"); err == nil {
		t.Error("a bad max_age is an error")
	}
}

func TestHumanDurations(t *testing.T) {
	for d, want := range map[time.Duration]string{-time.Minute: "0 min", 40 * time.Second: "1 min", 5 * time.Minute: "5 min", 89 * time.Minute: "89 min", 2 * time.Hour: "2 h", 47 * time.Hour: "47 h", 49 * time.Hour: "2 d", 80 * 24 * time.Hour: "80 d"} {
		if got := ago(d); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
	for d, want := range map[time.Duration]string{15 * time.Minute: "15m", 7 * time.Hour: "7h", 90 * time.Minute: "90m", 36 * time.Hour: "36h", 90 * time.Second: "1m30s"} {
		if got := within(d); got != want {
			t.Errorf("within(%v) = %q, want %q", d, got, want)
		}
	}
	_ = errors.New
}

func TestVerdictsForAScheduledJob(t *testing.T) {
	// t0 is Saturday 2026-10-17 12:00 UTC. The job is due Sundays 03:00 with 48h grace.
	sc, err := schedule.Parse("sun 03:00")
	if err != nil {
		t.Fatal(err)
	}
	w := Watch{Name: "restic-copy", Schedule: &sc, Grace: 48 * time.Hour}
	o, db := newObs(t, w)
	at := func(now time.Time) Status {
		o.Now = func() time.Time { return now }
		return status(t, o, "restic-copy")
	}

	// Listed on Saturday, never run: waiting until it is due on Sunday.
	o.Start(bg)
	if s := at(t0); s.State != StateWaiting || s.Line != "" || s.Notice != "" || s.Due != t0.Add(15*time.Hour) {
		t.Errorf("listed, not due yet: %+v", s)
	}
	// Due (Sunday 05:00), never run: pending, a notice and no problem.
	if s := at(t0.Add(17 * time.Hour)); s.State != StatePending || s.Line != "" ||
		s.Notice != "task restic-copy pending: due 2026-10-18 03:00 UTC, stale after 2026-10-20 03:00 UTC" {
		t.Errorf("due, within grace: %+v", s)
	}
	if n, p := o.Notices(bg), o.Problems(bg); len(n) != 1 || len(p) != 0 {
		t.Errorf("pending is a notice, not a problem: notices %v, problems %v", n, p)
	}
	// Past the grace: stale.
	if s := at(t0.Add(64 * time.Hour)); s.State != StateStale || s.Notice != "" ||
		!strings.Contains(s.Line, "task restic-copy stale: not seen to run since Hermes began watching it 3 d ago (due 2026-10-18 03:00 UTC, not done within its 48h grace)") {
		t.Errorf("never ran, past the grace: %+v", s)
	}

	// The laptop ran it late, on Monday 10:00: ok until next Sunday 03:00, counted from the schedule, not from the run.
	mon := t0.Add(46 * time.Hour)
	db.RecordJob(bg, "restic-copy", mon.Add(-time.Hour), mon, 0)
	if s := at(mon.Add(time.Hour)); s.State != StateOK || s.Line != "" || s.Notice != "" || !s.Due.Equal(time.Date(2026, 10, 25, 3, 0, 0, 0, time.UTC)) {
		t.Errorf("ran late: %+v", s)
	}
	if s := at(time.Date(2026, 10, 25, 2, 59, 0, 0, time.UTC)); s.State != StateOK {
		t.Errorf("just before it is due: %+v", s)
	}
	if s := at(time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC)); s.State != StatePending {
		t.Errorf("due a day and a half ago: %+v", s)
	}
	if s := at(time.Date(2026, 10, 27, 3, 0, 0, 0, time.UTC)); s.State != StateStale ||
		s.Line != "task restic-copy stale: last ok 8 d ago, due 2026-10-25 03:00 UTC, not done within its 48h grace" {
		t.Errorf("grace over: %+v", s)
	}
	// A failed run is a problem at once, pending or not.
	db.RecordJob(bg, "restic-copy", mon.Add(25*time.Hour), mon.Add(26*time.Hour), 1)
	if s := at(mon.Add(27 * time.Hour)); s.State != StateFailed || !strings.HasPrefix(s.Line, "task restic-copy failed (exit 1, ") {
		t.Errorf("failed: %+v", s)
	}
	if st := at(t0); st.Schedule != "sun 03:00" || st.Grace != "48h" || st.MaxAge != "" {
		t.Errorf("a scheduled job shows its schedule and grace: %+v", st)
	}
}

func TestScheduledJobFromTheManifest(t *testing.T) {
	ws, err := WatchesFor(manifest.Host{Jobs: map[string]manifest.Job{
		"restic-copy": {Schedule: "sun 03:00", Grace: "48h"},
		"caddy-sync":  {MaxAge: "15m"},
	}}, "/home/x")
	if err != nil {
		t.Fatal(err)
	}
	if ws[0].Name != "caddy-sync" || ws[0].MaxAge != 15*time.Minute || ws[0].Schedule != nil || ws[0].Describe() != "within 15m" {
		t.Errorf("max_age job: %+v", ws[0])
	}
	if ws[1].Schedule == nil || ws[1].Grace != 48*time.Hour || ws[1].Describe() != "on sun 03:00 with 48h grace" {
		t.Errorf("scheduled job: %+v", ws[1])
	}
}
