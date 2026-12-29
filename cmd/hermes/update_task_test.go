// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

var (
	taskMemos  = update.HomeItem{Service: "memos", Compose: "memos", Ref: "neosmemo/memos:26.11.0", Action: update.HomeUpdate, Current: "26.11.0", Candidate: "26.11.2", InRange: true, To: "neosmemo/memos:26.11.2"}
	taskJoplin = update.HomeItem{Service: "joplin", Compose: "joplin-app", Ref: "joplin/server:3.7.6", Action: update.HomeUpdate, Current: "3.7.6", Candidate: "3.7.7", InRange: true, To: "joplin/server:3.7.7"}
	taskNtfy   = update.HomeItem{Service: "ntfy", Compose: "ntfy", Ref: "binwiederhier/ntfy:v2.37.2", Action: update.HomePaired, Current: "v2.37.2", Candidate: "v2.37.3", InRange: true,
		Detail: "it runs on heracles at the same time", Newer: []update.Newer{{Version: "v2.38.1", Level: "minor", Why: "a minor: outside update: patch", Notes: "https://github.com/binwiederhier/ntfy/releases"}}}
)

// taskRig is an update task over a scripted update run.
type taskRig struct {
	t                   *updateTask
	plans               []update.HomePlan
	outcomes            []updateOutcome // what an applying run ends with
	notes               []string
	sent                []string // severity | title | body
	sendErr             error
	onApply             func() // changes the world between the plan and the applying run
	applied, planCalled int
}

func newTaskRig(t *testing.T) *taskRig {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	g := &taskRig{plans: []update.HomePlan{
		{Group: "a", Home: "atlas", Items: []update.HomeItem{taskMemos}},
		{Home: "atlas", Items: []update.HomeItem{taskJoplin, taskNtfy}},
	}}
	g.t = &updateTask{db: db, self: "atlas", now: time.Now, logf: func(string, ...any) {},
		run: func(ctx context.Context, apply bool, _, _ io.Writer) int {
			if apply && g.onApply != nil {
				g.onApply()
			}
			rep := reportOf(ctx)
			for _, p := range g.plans {
				rep.plan(p)
			}
			for _, n := range g.notes {
				rep.note(n)
			}
			if !apply {
				g.planCalled++
				return 0
			}
			g.applied++
			for _, o := range g.outcomes {
				rep.outcome(o.Group, o.Item, o.Result, o.Detail)
			}
			return 0
		},
		send: func(_ context.Context, severity, title, body string) error {
			if g.sendErr != nil {
				return g.sendErr
			}
			g.sent = append(g.sent, severity+" | "+title+" | "+body)
			return nil
		}}
	return g
}

// runner runs the rig's task through the real task runner in mode.
func (g *taskRig) runner(t *testing.T, mode string) *tasks.Runner {
	t.Helper()
	s, _ := schedule.Parse("daily 03:30")
	return &tasks.Runner{State: g.t.db, Entries: []tasks.Entry{{Task: g.t, Cfg: tasks.Config{Mode: mode, Schedule: s, Timeout: time.Minute, MaxObjects: 200, MaxBytes: 1}}}}
}

func (g *taskRig) last() string {
	if len(g.sent) == 0 {
		return ""
	}
	return g.sent[len(g.sent)-1]
}

// The plan is one item per service the run would update; a candidate a check holds is counted, not planned.
func TestTheUpdateTaskPlansWhatHermesUpdateWould(t *testing.T) {
	g := newTaskRig(t)
	p, err := g.t.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 || p.Items[0].ID != "memos" || p.Items[0].Reason != "26.11.0 -> 26.11.2 (group a)" || p.Items[1].ID != "joplin/joplin-app" {
		t.Fatalf("items: %+v", p.Items)
	}
	if !strings.Contains(p.Note, "1 held by a check") || !strings.Contains(p.Note, "1 newer versions not taken") {
		t.Errorf("note: %q", p.Note)
	}
	g.t.run = func(context.Context, bool, io.Writer, io.Writer) int { return 1 }
	if _, err := g.t.Plan(context.Background()); err == nil {
		t.Error("a plan that fails is an error")
	}
}

// A dry run sends the digest of what it would do, once: the same plan the next day says nothing new.
func TestADryRunSendsTheDigestOnce(t *testing.T) {
	g := newTaskRig(t)
	r := g.runner(t, manifest.ModeDryRun)
	if _, err := r.Run(context.Background(), "update", tasks.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if g.applied != 0 || len(g.sent) != 1 {
		t.Fatalf("applied %d, sent %v", g.applied, g.sent)
	}
	got := g.last()
	for _, want := range []string{"info | Updates on atlas: 2 would update, 1 held, 1 newer", "Would update (dry run):\n- joplin/joplin-app: 3.7.6 -> 3.7.7\n- memos: 26.11.0 -> 26.11.2 (group a)",
		"Held by a check:\n- ntfy: v2.37.2 -> v2.37.3, PAIRED: it runs on heracles", "Newer versions outside the range:\n- ntfy: v2.38.1 (minor): a minor: outside update: patch https://github.com/binwiederhier/ntfy/releases"} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q in:\n%s", want, got)
		}
	}
	if _, err := r.Run(context.Background(), "update", tasks.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(g.sent) != 1 {
		t.Errorf("the same plan again says nothing: %v", g.sent[1:])
	}
	// a new version outside the range is said, alone
	g.plans[1].Items[1].Newer = append(g.plans[1].Items[1].Newer, update.Newer{Version: "v3.0.0", Level: "major", Why: "a major: outside update: patch"})
	r.Run(context.Background(), "update", tasks.RunOptions{})
	if len(g.sent) != 2 || !strings.Contains(g.last(), "1 newer") || strings.Contains(g.last(), "v2.38.1") || !strings.Contains(g.last(), "v3.0.0") {
		t.Errorf("only what is new: %v", g.last())
	}
	// a run by hand prints its own plan: no digest
	r.Run(context.Background(), "update", tasks.RunOptions{Manual: true})
	if len(g.sent) != 2 {
		t.Errorf("a run by hand sent: %v", g.last())
	}
}

// An applied run says what it updated (notice), and what was rolled back or failed (warn), every time; what it did not reach is said with why.
func TestAnAppliedRunSaysHowEachServiceEnded(t *testing.T) {
	g := newTaskRig(t)
	r := g.runner(t, manifest.ModeOn)
	g.outcomes = []updateOutcome{{Group: "a", Item: taskMemos, Result: updApplied}}
	g.onApply = func() { g.plans[1].Items[0].Action = update.HomeCurrent } // joplin is current by the time the run reaches it
	run, err := r.Run(context.Background(), "update", tasks.RunOptions{})
	if err != nil || run.Status != state.StatusOK {
		t.Fatalf("%+v %v", run, err)
	}
	if len(g.sent) != 1 || !strings.HasPrefix(g.last(), "notice | Updates on atlas: 1 updated") || !strings.Contains(g.last(), "Updated:\n- memos: 26.11.0 -> 26.11.2 (group a)") {
		t.Fatalf("sent: %v", g.sent)
	}
	if run.Items[1].Outcome != state.ItemSkipped || !strings.Contains(run.Items[1].Error, "no longer an update when applied: CURRENT") {
		t.Errorf("joplin: %+v", run.Items[1])
	}

	g = newTaskRig(t)
	r = g.runner(t, manifest.ModeOn)
	g.outcomes = []updateOutcome{{Group: "a", Item: taskMemos, Result: updRolledBack, Detail: "memos did not get healthy in 5m0s"}}
	run, _ = r.Run(context.Background(), "update", tasks.RunOptions{})
	if run.Status != state.StatusFailed || run.Items[0].Outcome != state.ItemFailed || run.Items[1].Outcome != state.ItemSkipped ||
		!strings.Contains(run.Items[1].Error, "not reached") {
		t.Fatalf("rolled back: %+v", run)
	}
	got := g.last()
	if !strings.HasPrefix(got, "warn | Updates on atlas: 1 rolled back") || !strings.Contains(got, "Rolled back:\n- memos: 26.11.0 -> 26.11.2 (group a): memos did not get healthy in 5m0s") ||
		!strings.Contains(got, "Not updated now:\n- joplin/joplin-app: 3.7.6 -> 3.7.7: not reached") {
		t.Errorf("digest:\n%s", got)
	}
	// a backup that did not follow: the home's update is done, the run says it needs a person
	g = newTaskRig(t)
	r = g.runner(t, manifest.ModeOn)
	g.outcomes = []updateOutcome{{Group: "a", Item: taskMemos, Result: updFailed, Detail: "updated on atlas, but a backup did not follow: `hermes update services --sync-standby a` there"}}
	r.Run(context.Background(), "update", tasks.RunOptions{})
	if !strings.HasPrefix(g.last(), "warn | ") || !strings.Contains(g.last(), "Failed, needs a person:\n- memos: 26.11.0 -> 26.11.2 (group a): failed: updated on atlas, but a backup did not follow") {
		t.Errorf("not followed:\n%s", g.last())
	}
}

// A group that is not idle, or the kill switch, stops the run before a service: the digest says why the rest was not reached.
func TestARefusedRunSaysWhy(t *testing.T) {
	g := newTaskRig(t)
	r := g.runner(t, manifest.ModeOn)
	g.notes = []string{"group a: not now: group a is promoted"}
	run, _ := r.Run(context.Background(), "update", tasks.RunOptions{})
	if run.Items[0].Outcome != state.ItemSkipped || !strings.Contains(run.Items[0].Error, "not reached: group a: not now: group a is promoted") {
		t.Errorf("%+v", run.Items)
	}
	if !strings.Contains(g.last(), "Not updated now:") || !strings.Contains(g.last(), "group a is promoted") {
		t.Errorf("digest:\n%s", g.last())
	}
}

// A digest that could not be sent is logged, and what it said once is said again next time.
func TestADigestNotSentIsSaidAgain(t *testing.T) {
	g := newTaskRig(t)
	r := g.runner(t, manifest.ModeDryRun)
	g.sendErr = errors.New("ntfy is down")
	var logged []string
	g.t.logf = func(f string, a ...any) { logged = append(logged, f) }
	r.Run(context.Background(), "update", tasks.RunOptions{})
	if len(g.sent) != 0 || len(logged) == 0 {
		t.Fatalf("sent %v, logged %v", g.sent, logged)
	}
	g.sendErr = nil
	r.Run(context.Background(), "update", tasks.RunOptions{})
	if len(g.sent) != 1 || !strings.Contains(g.last(), "2 would update") {
		t.Errorf("said again: %v", g.sent)
	}
}

// A plan that fails is a digest of its own (warn), sent every time it fails.
func TestAFailedPlanIsSaid(t *testing.T) {
	g := newTaskRig(t)
	r := g.runner(t, manifest.ModeOn)
	g.t.run = func(_ context.Context, _ bool, _, stderr io.Writer) int {
		io.WriteString(stderr, "hermes: the registry is down\n")
		return 1
	}
	r.Run(context.Background(), "update", tasks.RunOptions{})
	if !strings.HasPrefix(g.last(), "warn | Updates on atlas: 1 failed") || !strings.Contains(g.last(), "the update task failed: planning: hermes: the registry is down") {
		t.Errorf("digest: %v", g.sent)
	}
}

// The update-available findings come from the task's last run: each service it would update, or did not; none once it is updated.
func TestUpdateFindingsComeFromTheLastRun(t *testing.T) {
	g := newTaskRig(t)
	now := time.Date(2026, 11, 23, 3, 30, 0, 0, time.UTC)
	g.t.now = func() time.Time { return now }
	if d := g.t.drift(); len(d) != 0 {
		t.Fatalf("no run yet: %+v", d)
	}
	r := g.runner(t, manifest.ModeDryRun)
	r.Run(context.Background(), "update", tasks.RunOptions{})
	if d := g.t.drift(); len(d) != 0 {
		t.Errorf("kept for a minute: %+v", d)
	}
	now = now.Add(findingsTTL)
	d := g.t.drift()
	if len(d) != 2 || d[0].Code != "update-available" || d[0].Severity != catalog.Info || d[0].Service != "memos" || d[1].Service != "joplin" ||
		!strings.Contains(d[0].Message, "26.11.0 -> 26.11.2 (group a): the update task would take it") {
		t.Fatalf("one finding per planned update: %+v", d)
	}
	g.outcomes = []updateOutcome{{Group: "a", Item: taskMemos, Result: updApplied}, {Item: taskJoplin, Result: updRolledBack, Detail: "not healthy"}}
	g.runner(t, manifest.ModeOn).Run(context.Background(), "update", tasks.RunOptions{})
	now = now.Add(findingsTTL)
	d = g.t.drift()
	if len(d) != 1 || d[0].Service != "joplin" || !strings.Contains(d[0].Message, "not updated: rolled-back: not healthy") {
		t.Errorf("only what is still not updated: %+v", d)
	}
}

// While the weekly digest is on, only what needs a person is sent at once; the rest waits for the digest.
func TestAQuietUpdateTaskTellsOnlyWhatNeedsAPerson(t *testing.T) {
	g := newTaskRig(t)
	g.t.quiet = true
	g.outcomes = []updateOutcome{{Group: "a", Item: taskMemos, Result: updApplied}, {Item: taskJoplin, Result: updApplied}}
	if _, err := g.runner(t, manifest.ModeOn).Run(context.Background(), "update", tasks.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(g.sent) != 0 {
		t.Fatalf("successes are not sent: %v", g.sent)
	}
	g.outcomes[1] = updateOutcome{Item: taskJoplin, Result: updRolledBack, Detail: "not healthy"}
	if _, err := g.runner(t, manifest.ModeOn).Run(context.Background(), "update", tasks.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := g.last(); !strings.HasPrefix(got, "warn | ") || !strings.Contains(got, "joplin") || strings.Contains(got, "memos") {
		t.Errorf("a rollback is sent at once, alone: %q", got)
	}
}

// hermes #366: Hermes stopped while the run applies. The service in progress (memos) ends, the run stops before the next (joplin), and the run is
// recorded as interrupted with those outcomes. The digest tells what was updated and what the next run takes, not a failure.
func TestAStopDuringTheRunFinishesTheServiceInProgress(t *testing.T) {
	g := newTaskRig(t)
	r := g.runner(t, manifest.ModeOn)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	g.t.run = func(ctx context.Context, apply bool, _, stderr io.Writer) int {
		rep := reportOf(ctx)
		for _, p := range g.plans {
			rep.plan(p)
		}
		if !apply {
			return 0
		}
		if stopBefore(ctx, "memos (group a)", stderr) {
			t.Error("nothing asked the run to stop yet")
		}
		stop() // SIGTERM while memos is updating
		if ctx.Err() != nil {
			t.Error("the run itself is never canceled: a service stopped between its steps could not be undone")
		}
		rep.outcome("a", taskMemos, updApplied, "")
		if !stopBefore(ctx, "joplin", stderr) {
			t.Error("the run is asked to stop before its next service")
		}
		return 1
	}
	run, err := r.Run(ctx, "update", tasks.RunOptions{})
	if err != nil || run.Status != state.StatusInterrupted || !strings.Contains(run.Error, "1 of 2 objects were not reached") {
		t.Fatalf("%+v %v", run, err)
	}
	if run.Items[0].Outcome != state.ItemDone || run.Items[1].Outcome != state.ItemSkipped ||
		run.Items[1].Error != "not reached: hermes was stopped before joplin; the next run takes it" {
		t.Errorf("items: %+v", run.Items)
	}
	got := g.last()
	if !strings.HasPrefix(got, "notice | Updates on atlas: 1 updated") || strings.Contains(got, "Failed, needs a person") ||
		!strings.Contains(got, "Not updated now:\n- joplin/joplin-app: 3.7.6 -> 3.7.7: not reached: hermes was stopped before joplin") {
		t.Errorf("digest:\n%s", got)
	}
	if lines := r.Problems(context.Background()); len(lines) != 0 {
		t.Errorf("a clean interruption is not a problem: %q", lines)
	}
}

// Hermes stopped while the run plans: nothing was changed, and the digest does not call it a failure that needs a person.
func TestAStopWhileTheUpdateTaskPlansIsNotAFailure(t *testing.T) {
	g := newTaskRig(t)
	r := g.runner(t, manifest.ModeOn)
	ctx, stop := context.WithCancel(context.Background())
	g.t.run = func(ctx context.Context, _ bool, _, stderr io.Writer) int {
		stop()
		<-ctx.Done()
		io.WriteString(stderr, "hermes: "+ctx.Err().Error()+"\n") // the plan's error wraps the cancellation in its own words
		return 1
	}
	run, err := r.Run(ctx, "update", tasks.RunOptions{})
	if err != nil || run.Status != state.StatusInterrupted || g.applied != 0 {
		t.Fatalf("%+v %v", run, err)
	}
	for _, s := range g.sent {
		if strings.Contains(s, "Failed, needs a person") {
			t.Errorf("an interrupted plan is not a failure: %s", s)
		}
	}
}

// The update task waits for its service in progress when Hermes stops, inside the unit's stop timeout.
func TestTheUpdateTaskIsAFinisherInsideTheUnitsStopTimeout(t *testing.T) {
	var task tasks.Task = &updateTask{}
	f, ok := task.(tasks.Finisher)
	if !ok || f.Grace() <= 0 {
		t.Fatal("the update task must be a tasks.Finisher")
	}
	b, err := os.ReadFile("../../deploy/hermes.service")
	if err != nil {
		t.Fatal(err)
	}
	var stop time.Duration
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "TimeoutStopSec="); ok {
			if stop, err = time.ParseDuration(strings.Replace(v, "min", "m", 1)); err != nil {
				t.Fatalf("TimeoutStopSec=%s: %v", v, err)
			}
		}
	}
	if !strings.Contains(string(b), "\nKillMode=mixed\n") {
		t.Error("KillMode=mixed: systemd's stop signal must not reach the docker command the update in progress waits for")
	}
	if stop < f.Grace()+time.Minute {
		t.Errorf("TimeoutStopSec (%v) must leave the update's grace (%v) a margin, or systemd kills Hermes mid-update", stop, f.Grace())
	}
}

// An advisory that covers a version that runs is told at once, even by a quiet task, once, as a warning; one the update fixes is not.
func TestASecurityAdvisoryIsToldAtOnceAndOnce(t *testing.T) {
	g := newTaskRig(t)
	g.t.quiet = true
	kutt := update.HomeItem{Service: "kutt", Compose: "server", Ref: "kutt-server:v3.2.7-longurl", Action: update.HomeBuilt, Current: "v3.2.7-longurl",
		Advisories: []update.Advisory{{ID: "GHSA-a", Severity: "critical", Summary: "a hole", URL: "https://x/a", Fixed: "3.2.8"}, {ID: "GHSA-b", Severity: "high", Taken: true}}}
	g.plans = []update.HomePlan{{Home: "atlas", Items: []update.HomeItem{kutt}}}
	r := g.runner(t, manifest.ModeDryRun)
	if _, err := r.Run(context.Background(), "update", tasks.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(g.sent) != 1 || !strings.HasPrefix(g.sent[0], "warn | ") || !strings.Contains(g.sent[0], "GHSA-a (critical): a hole; fixed in 3.2.8 https://x/a") || strings.Contains(g.sent[0], "GHSA-b") {
		t.Fatalf("sent: %q", g.sent)
	}
	if _, err := r.Run(context.Background(), "update", tasks.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(g.sent) != 1 {
		t.Errorf("said again: %q", g.sent)
	}
}

// An advisory the manifest accepts is not told while it has no fix, and is told once it has one, even when it was told before it was accepted.
func TestAnAcceptedAdvisoryIsToldOnceItHasAFix(t *testing.T) {
	g := newTaskRig(t)
	g.t.quiet = true
	r := g.runner(t, manifest.ModeDryRun)
	run := func(a update.Advisory) {
		t.Helper()
		a.ID, a.Severity, a.Summary, a.URL = "GHSA-a", "medium", "a hole", "https://x/a"
		g.plans = []update.HomePlan{{Home: "atlas", Items: []update.HomeItem{{Service: "kutt", Compose: "server", Action: update.HomeBuilt, Current: "v3.2.7", Advisories: []update.Advisory{a}}}}}
		if _, err := r.Run(context.Background(), "update", tasks.RunOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	run(update.Advisory{})
	if len(g.sent) != 1 {
		t.Fatalf("not accepted: %q", g.sent)
	}
	run(update.Advisory{Accepted: "as designed"})
	if len(g.sent) != 1 {
		t.Fatalf("accepted: %q", g.sent)
	}
	run(update.Advisory{Accepted: "as designed", Fixed: "3.2.8"})
	if len(g.sent) != 2 || !strings.Contains(g.sent[1], "fixed in 3.2.8 (accepted in the manifest while it had no fix)") {
		t.Fatalf("fixed: %q", g.sent)
	}
	items := g.plans[0].Items
	if l := acceptedLines(items); len(l) != 0 {
		t.Errorf("one with a fix is listed as accepted: %q", l)
	}
	items[0].Advisories[0].Fixed = ""
	if l := acceptedLines(items); len(l) != 1 || !strings.Contains(l[0], "GHSA-a (medium): as designed") {
		t.Errorf("accepted lines: %q", l)
	}
}
