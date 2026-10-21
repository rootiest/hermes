// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type shadowRig struct {
	t     *testing.T
	db    *state.DB
	now   time.Time
	logs  []string
	every time.Duration
	subs  []ShadowSubject
	sh    *Shadow
	start time.Time
}

func newShadowRig(t *testing.T, every time.Duration) *shadowRig {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := &shadowRig{t: t, db: db, now: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC), every: every}
	r.start = r.now.Add(-30 * 24 * time.Hour)
	r.subs = []ShadowSubject{{Service: "gitea", Subject: "gitea.db", Every: every}}
	r.sh = &Shadow{State: db, Subjects: r.subs, Started: r.start, Now: func() time.Time { return r.now },
		Logf: func(f string, a ...any) { r.logs = append(r.logs, fmt.Sprintf(f, a...)) }}
	return r
}

// run records a comparison made ago before the rig's now.
func (r *shadowRig) run(subject, verdict, summary string, ago time.Duration) {
	r.t.Helper()
	at := r.now.Add(-ago)
	if _, err := r.db.RecordReplicaRun(context.Background(), state.ReplicaRun{Service: "gitea", Subject: subject, Kind: "sqlite", Started: at, Finished: at, Verdict: verdict, Summary: summary}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *shadowRig) check() []Finding {
	r.t.Helper()
	if err := r.sh.Check(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	return r.sh.Findings()
}

func TestAMismatchIsAFindingOnlyOnceItHasLasted(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	r.run("gitea.db", state.VerdictMatch, "", 2*time.Hour)
	r.run("gitea.db", state.VerdictMismatch, "table sessions differs", 50*time.Minute)
	r.run("gitea.db", state.VerdictMismatch, "table sessions differs", 10*time.Minute)
	if f := r.check(); len(f) != 0 {
		t.Fatalf("50 minutes of mismatch is under the hour: %+v", f)
	}
	if len(r.logs) != 1 || !strings.Contains(r.logs[0], "does not match the standby (since 11:10 UTC)") {
		t.Fatalf("the change is logged: %q", r.logs)
	}
	r.now = r.now.Add(15 * time.Minute)
	r.run("gitea.db", state.VerdictMismatch, "table users differs", 1*time.Minute)
	f := r.check()
	if len(f) != 1 || f[0].Code != DriftMismatch || f[0].Service != "gitea" || f[0].Severity != "warn" {
		t.Fatalf("%+v", f)
	}
	for _, want := range []string{"replica gitea (gitea.db)", "does not match", "65 min", "2026-10-20 11:10 UTC", "table users differs"} {
		if !strings.Contains(f[0].Message, want) {
			t.Errorf("message %q lacks %q", f[0].Message, want)
		}
	}
	if strings.Contains(f[0].Message, "sessions") {
		t.Errorf("the finding says what the newest comparison said: %q", f[0].Message)
	}
}

func TestTheStreakStartsAfterTheLastCleanRun(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	// an old mismatch, cured, then a new one: the finding counts from the new one
	r.run("gitea.db", state.VerdictMismatch, "ancient", 5*time.Hour)
	r.run("gitea.db", state.VerdictMatch, "", 4*time.Hour)
	r.run("gitea.db", state.VerdictMismatch, "recent", 90*time.Minute)
	r.run("gitea.db", state.VerdictMismatch, "recent", 1*time.Minute)
	f := r.check()
	if len(f) != 1 || !strings.Contains(f[0].Message, "since 2026-10-20 10:30 UTC") || !strings.Contains(f[0].Message, "recent") || strings.Contains(f[0].Message, "ancient") {
		t.Fatalf("%+v", f)
	}
	// an explained run also ends the streak
	r2 := newShadowRig(t, 5*time.Minute)
	r2.run("gitea.db", state.VerdictMismatch, "x", 3*time.Hour)
	r2.run("gitea.db", state.VerdictExplained, "", 2*time.Hour)
	r2.run("gitea.db", state.VerdictMismatch, "x", 5*time.Minute)
	if f := r2.check(); len(f) != 0 {
		t.Fatalf("a new streak of five minutes: %+v", f)
	}
}

func TestACuredMismatchGoesAway(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	r.run("gitea.db", state.VerdictMismatch, "x", 3*time.Hour)
	r.run("gitea.db", state.VerdictMismatch, "x", 2*time.Hour)
	if f := r.check(); len(f) != 1 {
		t.Fatalf("%+v", f)
	}
	r.run("gitea.db", state.VerdictMatch, "", 1*time.Minute)
	if f := r.check(); len(f) != 0 {
		t.Fatalf("%+v", f)
	}
	last := r.logs[len(r.logs)-1]
	if !strings.Contains(last, "matches the standby (day 1 of 3)") {
		t.Errorf("%q", last)
	}
}

func TestAGapThatLastsIsAFindingOfItsOwn(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	r.run("gitea.db", state.VerdictMatch, "", 4*time.Hour)
	r.run("gitea.db", state.VerdictError, "the owner's index: connection refused", 2*time.Hour)
	r.run("gitea.db", state.VerdictError, "the owner's index: connection refused", 4*time.Minute)
	f := r.check()
	if len(f) != 1 || f[0].Code != DriftGap || !strings.Contains(f[0].Message, "could not be compared") || !strings.Contains(f[0].Message, "connection refused") {
		t.Fatalf("%+v", f)
	}
}

func TestASlowScheduleNeedsMoreThanTwoIntervals(t *testing.T) {
	r := newShadowRig(t, 3*time.Hour)
	r.run("gitea.db", state.VerdictMismatch, "x", 150*time.Minute)
	r.run("gitea.db", state.VerdictMismatch, "x", 10*time.Minute)
	if f := r.check(); len(f) != 0 {
		t.Fatalf("under two intervals (6 h): %+v", f)
	}
	r.now = r.now.Add(7 * time.Hour)
	r.run("gitea.db", state.VerdictMismatch, "x", 1*time.Minute)
	if f := r.check(); len(f) != 1 {
		t.Fatalf("%+v", f)
	}
}

func TestASilentShadowIsAFindingWhateverItLastSaid(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	r.run("gitea.db", state.VerdictMatch, "", 2*time.Hour)
	f := r.check()
	if len(f) != 1 || f[0].Code != DriftStale || !strings.Contains(f[0].Message, "has not been compared") || !strings.Contains(f[0].Message, "2 h") {
		t.Fatalf("%+v", f)
	}
	// a comparison inside 3 intervals and 10 minutes (25 min here, so the floor of 30 min applies) is not silence
	r2 := newShadowRig(t, 5*time.Minute)
	r2.run("gitea.db", state.VerdictMatch, "", 29*time.Minute)
	if f := r2.check(); len(f) != 0 {
		t.Fatalf("%+v", f)
	}
	r3 := newShadowRig(t, 5*time.Minute)
	r3.run("gitea.db", state.VerdictMatch, "", 31*time.Minute)
	if f := r3.check(); len(f) != 1 || f[0].Code != DriftStale {
		t.Fatalf("%+v", f)
	}
}

func TestNoComparisonYetIsStaleOnlyAfterAWhileSinceStart(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	r.sh.Started = r.now.Add(-10 * time.Minute)
	if f := r.check(); len(f) != 0 || len(r.logs) != 0 {
		t.Fatalf("just started: %+v %q", f, r.logs)
	}
	r.sh.Started = r.now.Add(-45 * time.Minute)
	f := r.check()
	if len(f) != 1 || f[0].Code != DriftStale || !strings.Contains(f[0].Message, "since Hermes started") {
		t.Fatalf("%+v", f)
	}
}

func TestACleanSubjectIsLoggedOncePerDay(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	for i := 0; i < 3; i++ {
		r.run("gitea.db", state.VerdictMatch, "", time.Duration(30-i*10)*time.Minute)
	}
	r.check()
	r.check()
	r.run("gitea.db", state.VerdictMatch, "", 0)
	r.check()
	if len(r.logs) != 1 || r.logs[0] != "hermes: shadow: replica gitea (gitea.db) matches the standby (day 1 of 3)" {
		t.Fatalf("one line while nothing changes: %q", r.logs)
	}
	r.now = r.now.Add(24 * time.Hour)
	r.run("gitea.db", state.VerdictMatch, "", 0)
	r.check()
	if len(r.logs) != 2 || !strings.Contains(r.logs[1], "(day 2 of 3)") {
		t.Fatalf("the next day is logged: %q", r.logs)
	}
}

func TestAWeekCleanIsReady(t *testing.T) {
	r := newShadowRig(t, time.Hour)
	for h := 8 * 24; h >= 0; h-- {
		r.run("gitea.db", state.VerdictMatch, "", time.Duration(h)*time.Hour)
	}
	if f := r.check(); len(f) != 0 {
		t.Fatalf("%+v", f)
	}
	if len(r.logs) != 1 || !strings.Contains(r.logs[0], "is ready: it has matched the standby for") {
		t.Fatalf("%q", r.logs)
	}
}

func TestOnlyDeclaredSubjectsAreJudged(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	r.run("old.db", state.VerdictMismatch, "x", 5*time.Hour) // not in the manifest any more
	r.run("old.db", state.VerdictMismatch, "x", 1*time.Minute)
	r.run("gitea.db", state.VerdictMatch, "", 1*time.Minute)
	if f := r.check(); len(f) != 0 {
		t.Fatalf("%+v", f)
	}
	if len(r.logs) != 1 || strings.Contains(r.logs[0], "old.db") {
		t.Fatalf("%q", r.logs)
	}
}

func TestFindingsAreACopyAndSortedByService(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	r.subs = append(r.subs, ShadowSubject{Service: "atlas-thing", Subject: "x.db", Every: 5 * time.Minute})
	r.sh.Subjects = r.subs
	for _, svc := range []string{"gitea", "atlas-thing"} {
		subj := "gitea.db"
		if svc == "atlas-thing" {
			subj = "x.db"
		}
		for _, ago := range []time.Duration{3 * time.Hour, 1 * time.Minute} {
			at := r.now.Add(-ago)
			if _, err := r.db.RecordReplicaRun(context.Background(), state.ReplicaRun{Service: svc, Subject: subj, Kind: "sqlite", Started: at, Finished: at, Verdict: state.VerdictMismatch}); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := r.check()
	if len(f) != 2 || f[0].Service != "atlas-thing" || f[1].Service != "gitea" {
		t.Fatalf("%+v", f)
	}
	f[0].Message = "changed"
	if r.sh.Findings()[0].Message == "changed" {
		t.Error("Findings must return a copy")
	}
}

func TestSilenceAtASlowScheduleIsThreeIntervalsAndTenMinutes(t *testing.T) {
	r := newShadowRig(t, 3*time.Hour)
	r.run("gitea.db", state.VerdictMatch, "", 9*time.Hour+5*time.Minute) // under 3 x 3 h + 10 min
	if f := r.check(); len(f) != 0 {
		t.Fatalf("%+v", f)
	}
	r2 := newShadowRig(t, 3*time.Hour)
	r2.run("gitea.db", state.VerdictMatch, "", 9*time.Hour+15*time.Minute)
	if f := r2.check(); len(f) != 1 || f[0].Code != DriftStale {
		t.Fatalf("%+v", f)
	}
}

func TestTheDayNeverPassesTheWindowEvenWhenTheSubjectIsNotReady(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute)
	// eight clean days, but far too few comparisons for the schedule: clean, not ready
	for d := 8; d >= 0; d-- {
		r.run("gitea.db", state.VerdictMatch, "", time.Duration(d)*24*time.Hour)
	}
	r.run("gitea.db", state.VerdictMatch, "", time.Minute)
	r.check()
	if len(r.logs) != 1 || !strings.Contains(r.logs[0], "(day 3 of 3)") {
		t.Fatalf("%q", r.logs)
	}
}

// The shadow judges flapping over the last day only, not over the whole window: noise a manifest fix has since ended must not keep a subject waiting. A subject
// whose comparison is still not holding still is not ready, however long it has not had a lasting mismatch.
func TestTheShadowLooksBackADayForFlapping(t *testing.T) {
	build := func(mismatchHoursAgo ...int) *shadowRig {
		r := newShadowRig(t, time.Hour)
		bad := map[int]bool{}
		for _, h := range mismatchHoursAgo {
			bad[h] = true
		}
		for h := 75; h >= 1; h-- { // hourly, for 75 hours: a clean stretch longer than the 72-hour window, the schedule kept
			if bad[h] {
				r.run("gitea.db", state.VerdictMismatch, "table sessions differs", time.Duration(h)*time.Hour)
			} else {
				r.run("gitea.db", state.VerdictMatch, "", time.Duration(h)*time.Hour)
			}
		}
		return r
	}
	lastLine := func(r *shadowRig) string {
		r.check()
		return r.logs[len(r.logs)-1]
	}
	// three mismatches long ago, each gone at the next comparison: ready
	if l := lastLine(build(60, 50, 40)); !strings.Contains(l, "is ready") {
		t.Errorf("noise from before the last day: %q", l)
	}
	// the same three within the last day: not ready, and not for a lasting mismatch
	if l := lastLine(build(20, 12, 5)); !strings.Contains(l, "matches the standby (day 3 of 3)") {
		t.Errorf("noise in the last day: %q", l)
	}
	// two within the last day are not a pattern
	if l := lastLine(build(20, 5)); !strings.Contains(l, "is ready") {
		t.Errorf("two odd comparisons: %q", l)
	}
}
