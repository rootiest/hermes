// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var bg = context.Background()

// fake is a task whose behavior the test scripts.
type fake struct {
	name    string
	plan    func(context.Context) (Plan, error)
	apply   func(context.Context, Plan) ([]Outcome, error)
	applied atomic.Int32
}

func (f *fake) Name() string { return f.name }
func (f *fake) Plan(ctx context.Context) (Plan, error) {
	if f.plan != nil {
		return f.plan(ctx)
	}
	return Plan{}, nil
}
func (f *fake) Apply(ctx context.Context, p Plan) ([]Outcome, error) {
	f.applied.Add(1)
	if f.apply != nil {
		return f.apply(ctx, p)
	}
	out := make([]Outcome, len(p.Items))
	for i := range out {
		out[i] = Outcome{State: state.ItemDone}
	}
	return out, nil
}

func items(n int, each int64) Plan {
	p := Plan{}
	for i := 0; i < n; i++ {
		p.Items = append(p.Items, Item{Kind: "image", ID: string(rune('a' + i)), Reason: "test", Bytes: each})
	}
	return p
}

func cfg(mode string) Config {
	s, _ := schedule.Parse("every 1h")
	return Config{Mode: mode, Schedule: s, Timeout: 2 * time.Second, MaxObjects: 5, MaxBytes: 1000}
}

type rig struct {
	r    *Runner
	db   *state.DB
	dir  string
	logs *syncLog
}

type syncLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *syncLog) add(f string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, strings.TrimSpace(strings.ReplaceAll(sprintf(f, a...), "\n", " ")))
}
func (l *syncLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func newRig(t *testing.T, entries ...Entry) *rig {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	l := &syncLog{}
	return &rig{r: &Runner{State: db, Entries: entries, KillSwitch: filepath.Join(dir, "tasks.off"), LockFile: filepath.Join(dir, "tasks.lock"), Logf: l.add}, db: db, dir: dir, logs: l}
}

func (g *rig) kill(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(g.r.KillSwitch, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDryRunPlansAndRecordsButNeverApplies(t *testing.T) {
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { return items(2, 100), nil }}
	g := newRig(t, Entry{f, cfg(manifest.ModeDryRun)})
	run, err := g.r.Run(bg, "t", RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if f.applied.Load() != 0 || run.Applied || run.Mode != manifest.ModeDryRun || run.Status != state.StatusOK || run.Objects != 2 || run.Bytes != 200 {
		t.Errorf("dry-run: %+v (applied %d)", run, f.applied.Load())
	}
	got, _ := g.db.Run(bg, run.ID)
	if got == nil || len(got.Items) != 2 || got.Items[0].Outcome != state.ItemPlanned || got.Items[0].Reason != "test" {
		t.Errorf("recorded items: %+v", got)
	}
}

func TestOnAppliesAndRecordsOutcomes(t *testing.T) {
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { return items(3, 10), nil },
		apply: func(_ context.Context, p Plan) ([]Outcome, error) {
			return []Outcome{{State: state.ItemDone}, {State: state.ItemSkipped, Err: "now in use"}, {State: state.ItemDone}}, nil
		}}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	run, err := g.r.Run(bg, "t", RunOptions{})
	if err != nil || run.Status != state.StatusOK || !run.Applied {
		t.Fatalf("%+v %v", run, err)
	}
	got, _ := g.db.Run(bg, run.ID)
	if got.Items[0].Outcome != state.ItemDone || got.Items[1].Outcome != state.ItemSkipped || got.Items[1].Error != "now in use" {
		t.Errorf("outcomes: %+v", got.Items)
	}
}

func TestAFailedItemFailsTheRun(t *testing.T) {
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { return items(2, 1), nil },
		apply: func(context.Context, Plan) ([]Outcome, error) {
			return []Outcome{{State: state.ItemDone}, {State: state.ItemFailed, Err: "boom"}}, nil
		}}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	run, _ := g.r.Run(bg, "t", RunOptions{})
	if run.Status != state.StatusFailed || !strings.Contains(run.Error, "1 of 2") {
		t.Errorf("%+v", run)
	}
}

func TestApplyErrorAndMissingOutcomes(t *testing.T) {
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { return items(2, 1), nil },
		apply: func(context.Context, Plan) ([]Outcome, error) { return nil, errors.New("docker went away") }}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	run, _ := g.r.Run(bg, "t", RunOptions{})
	if run.Status != state.StatusFailed || run.Error != "docker went away" {
		t.Errorf("apply error: %+v", run)
	}
	f.apply = func(context.Context, Plan) ([]Outcome, error) { return []Outcome{{State: state.ItemDone}}, nil } // one outcome for two items
	run, _ = g.r.Run(bg, "t", RunOptions{})
	got, _ := g.db.Run(bg, run.ID)
	if run.Status != state.StatusFailed || got.Items[1].Outcome != state.ItemFailed {
		t.Errorf("a missing outcome counts as a failure: %+v %+v", run, got.Items)
	}
}

func TestPlanErrorIsRecorded(t *testing.T) {
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { return Plan{}, errors.New("cannot list images") }}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	run, err := g.r.Run(bg, "t", RunOptions{})
	if err != nil || run.Status != state.StatusFailed || run.Error != "cannot list images" || f.applied.Load() != 0 {
		t.Errorf("%+v %v", run, err)
	}
	if last, _ := g.db.Last(bg, "t"); last == nil || last.Status != state.StatusFailed {
		t.Error("the failure is in the history")
	}
}

func TestKillSwitchTurnsOnIntoDryRunAtOnce(t *testing.T) {
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { return items(1, 1), nil }}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	g.kill(t)
	if got := g.r.EffectiveMode(cfg(manifest.ModeOn)); got != manifest.ModeDryRun {
		t.Errorf("effective mode with the switch on: %s", got)
	}
	run, _ := g.r.Run(bg, "t", RunOptions{})
	if f.applied.Load() != 0 || run.Applied || run.Mode != manifest.ModeDryRun {
		t.Errorf("a scheduled run under the kill switch must not apply: %+v", run)
	}
	if _, err := g.r.Run(bg, "t", RunOptions{Manual: true, Apply: true}); !errors.Is(err, ErrKilled) || f.applied.Load() != 0 {
		t.Errorf("a manual apply is refused too: %v", err)
	}
	os.Remove(g.r.KillSwitch) // no restart needed
	if run, _ = g.r.Run(bg, "t", RunOptions{}); !run.Applied {
		t.Errorf("removing the file lets the task apply again: %+v", run)
	}
}

func TestOffNeverRunsButCanBePlanned(t *testing.T) {
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { return items(1, 1), nil }}
	g := newRig(t, Entry{f, cfg(manifest.ModeOff)})
	if _, err := g.r.Run(bg, "t", RunOptions{}); !errors.Is(err, ErrOff) {
		t.Errorf("off: %v", err)
	}
	if _, err := g.r.Run(bg, "t", RunOptions{Manual: true, Apply: true}); !errors.Is(err, ErrOff) {
		t.Errorf("off, even by hand: %v", err)
	}
	if p, err := g.r.Plan(bg, "t"); err != nil || len(p.Items) != 1 {
		t.Errorf("a plan is read only and allowed: %v %v", p, err)
	}
	if runs, _ := g.db.Runs(bg, "", 10); len(runs) != 0 {
		t.Errorf("planning records nothing: %+v", runs)
	}
	if _, err := g.r.Run(bg, "nope", RunOptions{}); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("unknown: %v", err)
	}
}

func TestManualRunsFollowTheFlagNotTheMode(t *testing.T) {
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { return items(1, 1), nil }}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	if run, _ := g.r.Run(bg, "t", RunOptions{Manual: true}); run.Applied || run.Mode != manifest.ModeDryRun || !run.Manual {
		t.Errorf("a manual run without --apply is a dry-run even for an 'on' task: %+v", run)
	}
	g2 := newRig(t, Entry{f, cfg(manifest.ModeDryRun)})
	if run, _ := g2.r.Run(bg, "t", RunOptions{Manual: true, Apply: true}); !run.Applied || run.Mode != manifest.ModeOn {
		t.Errorf("--apply by hand works on a dry-run task: that is how the first real run is made: %+v", run)
	}
}

func TestBoundsRefuseALargePlan(t *testing.T) {
	big := &fake{name: "objects", plan: func(context.Context) (Plan, error) { return items(6, 1), nil }}   // limit is 5 objects
	heavy := &fake{name: "bytes", plan: func(context.Context) (Plan, error) { return items(2, 600), nil }} // limit is 1000 bytes
	g := newRig(t, Entry{big, cfg(manifest.ModeOn)}, Entry{heavy, cfg(manifest.ModeOn)})
	for _, name := range []string{"objects", "bytes"} {
		run, _ := g.r.Run(bg, name, RunOptions{})
		if run.Status != state.StatusFailed || !strings.Contains(run.Error, "refused") || !strings.Contains(run.Error, "--large") {
			t.Errorf("%s: %+v", name, run)
		}
		if run.Objects == 0 {
			t.Errorf("%s: the refused plan is still recorded so it can be read", name)
		}
	}
	if big.applied.Load()+heavy.applied.Load() != 0 {
		t.Error("nothing is applied beyond the bounds")
	}
	// A scheduled run can never be large; a person can allow it by hand.
	if _, err := g.r.Run(bg, "objects", RunOptions{Large: true}); err != nil || big.applied.Load() != 0 {
		t.Errorf("Large without Manual is ignored: %v %d", err, big.applied.Load())
	}
	if run, _ := g.r.Run(bg, "objects", RunOptions{Manual: true, Apply: true, Large: true}); run.Status != state.StatusOK || big.applied.Load() != 1 {
		t.Errorf("--large by hand: %+v", run)
	}
}

func TestTimeoutIsRecordedAndSlotStaysTakenUntilTheTaskReturns(t *testing.T) {
	release := make(chan struct{})
	f := &fake{name: "t", plan: func(context.Context) (Plan, error) { <-release; return Plan{}, nil }} // ignores its context
	c := cfg(manifest.ModeOn)
	c.Timeout = 50 * time.Millisecond
	g := newRig(t, Entry{f, c})
	run, err := g.r.Run(bg, "t", RunOptions{})
	if err != nil || run.Status != state.StatusTimeout {
		t.Fatalf("%+v %v", run, err)
	}
	run, _ = g.r.Run(bg, "t", RunOptions{})
	if run.Status != state.StatusFailed || !strings.Contains(run.Error, "still running") {
		t.Errorf("a task that ignored its timeout cannot start twice: %+v", run)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		g.r.mu.Lock()
		busy := g.r.busy["t"]
		g.r.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if run, _ = g.r.Run(bg, "t", RunOptions{}); run.Status != state.StatusOK {
		t.Errorf("once it returns the slot is free: %+v", run)
	}
}

func TestPanicFailsOnlyThatTask(t *testing.T) {
	bad := &fake{name: "bad", plan: func(context.Context) (Plan, error) { panic("oops") }}
	bad2 := &fake{name: "bad2", plan: func(context.Context) (Plan, error) { return items(1, 1), nil },
		apply: func(context.Context, Plan) ([]Outcome, error) { panic("in apply") }}
	good := &fake{name: "good"}
	g := newRig(t, Entry{bad, cfg(manifest.ModeOn)}, Entry{bad2, cfg(manifest.ModeOn)}, Entry{good, cfg(manifest.ModeOn)})
	for _, name := range []string{"bad", "bad2"} {
		run, err := g.r.Run(bg, name, RunOptions{})
		if err != nil || run.Status != state.StatusPanic || !strings.Contains(run.Error, "panic") {
			t.Errorf("%s: %+v %v", name, run, err)
		}
	}
	if run, _ := g.r.Run(bg, "good", RunOptions{}); run.Status != state.StatusOK {
		t.Errorf("the other tasks keep working: %+v", run)
	}
	if run, _ := g.r.Run(bg, "bad", RunOptions{}); run.Status != state.StatusPanic {
		t.Errorf("and a panicked task is free to run again (and panic again): %+v", run)
	}
	if !strings.Contains(g.logs.text(), "panicked") {
		t.Error("the stack goes to the log")
	}
}

func TestTheRunLockIsSharedAcrossRunners(t *testing.T) {
	// The daemon and `hermes tasks run` are two Runners on the same lock file.
	in := make(chan struct{})
	release := make(chan struct{})
	slow := &fake{name: "t", plan: func(context.Context) (Plan, error) { close(in); <-release; return Plan{}, nil }}
	g := newRig(t, Entry{slow, cfg(manifest.ModeOn)})
	other := &Runner{State: g.db, Entries: []Entry{{&fake{name: "u"}, cfg(manifest.ModeOn)}}, LockFile: g.r.LockFile}
	done := make(chan struct{})
	go func() { g.r.Run(bg, "t", RunOptions{}); close(done) }()
	<-in
	if _, err := other.Run(bg, "u", RunOptions{}); !errors.Is(err, ErrBusy) {
		t.Errorf("a second runner must be refused while the first holds the lock: %v", err)
	}
	close(release)
	<-done
	if _, err := other.Run(bg, "u", RunOptions{}); err != nil {
		t.Errorf("and admitted once it is released: %v", err)
	}
}

func TestConfigFromAppliesDefaults(t *testing.T) {
	c, err := ConfigFrom(manifest.TaskConfig{Schedule: "daily 04:13"})
	if err != nil || c.Mode != manifest.ModeDryRun || c.Timeout != 10*time.Minute || c.MaxObjects != 200 || c.MaxBytes != 20e9 {
		t.Errorf("defaults: %+v %v", c, err)
	}
	c, err = ConfigFrom(manifest.TaskConfig{Mode: "on", Schedule: "every 5m", Timeout: "30s", MaxObjects: 7, MaxGB: 3})
	if err != nil || c.Mode != "on" || c.Timeout != 30*time.Second || c.MaxObjects != 7 || c.MaxBytes != 3e9 {
		t.Errorf("overrides: %+v %v", c, err)
	}
	if _, err := ConfigFrom(manifest.TaskConfig{Schedule: "never"}); err == nil {
		t.Error("a bad schedule is an error")
	}
}

func TestSelftestRunsEndToEndFromTheManifest(t *testing.T) {
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"a": {Maintenance: &manifest.Maintenance{Selftest: &manifest.TaskConfig{Mode: "on", Schedule: "every 1h"}}}, "b": {}}}
	entries, err := ForHost(m, "a", Deps{})
	if err != nil || len(entries) != 1 {
		t.Fatalf("%v %v", entries, err)
	}
	g := newRig(t, entries...)
	run, err := g.r.Run(bg, "selftest", RunOptions{})
	if err != nil || run.Status != state.StatusOK || run.Objects != 0 || !strings.Contains(run.Summary, "nothing to do") {
		t.Errorf("%+v %v", run, err)
	}
	if none, _ := ForHost(m, "b", Deps{}); len(none) != 0 {
		t.Errorf("a host with no maintenance block has no tasks: %v", none)
	}
}

func TestFailedTasksAreReportedUntilARunSucceeds(t *testing.T) {
	ok := &fake{name: "fine"}
	bad := &fake{name: "prune", plan: func(context.Context) (Plan, error) {
		return Plan{}, errors.New("refusing to plan: x-ci:1 is on the\n  never-remove list")
	}}
	off := &fake{name: "idle", plan: func(context.Context) (Plan, error) { return Plan{}, errors.New("would fail") }}
	g := newRig(t, Entry{ok, cfg(manifest.ModeOn)}, Entry{bad, cfg(manifest.ModeOn)}, Entry{off, cfg(manifest.ModeDryRun)})
	g.r.Now = func() time.Time { return time.Date(2026, 10, 17, 4, 41, 0, 0, time.UTC) }
	if lines := g.r.Problems(bg); len(lines) != 0 {
		t.Fatalf("nothing has run: %v", lines)
	}
	g.r.Run(bg, "fine", RunOptions{})
	g.r.Run(bg, "prune", RunOptions{})
	g.r.Run(bg, "idle", RunOptions{})
	lines := g.r.Problems(bg)
	if len(lines) != 2 || lines[0] != "task idle failed (2026-10-17 04:41 UTC): would fail" ||
		lines[1] != "task prune failed (2026-10-17 04:41 UTC): refusing to plan: x-ci:1 is on the never-remove list" {
		t.Errorf("failed runs show, on one line each: %q", lines)
	}
	// It works again: the line goes.
	bad.plan = nil
	g.r.Run(bg, "prune", RunOptions{})
	if lines = g.r.Problems(bg); len(lines) != 1 || !strings.HasPrefix(lines[0], "task idle failed") {
		t.Errorf("after a good run: %q", lines)
	}
	// A task that is off is not reported, and a long error is cut.
	g.r.Entries[2].Cfg.Mode = manifest.ModeOff
	if lines = g.r.Problems(bg); len(lines) != 0 {
		t.Errorf("a task that is off: %q", lines)
	}
	long := &fake{name: "long", plan: func(context.Context) (Plan, error) { return Plan{}, errors.New(strings.Repeat("word ", 100)) }}
	g2 := newRig(t, Entry{long, cfg(manifest.ModeOn)})
	g2.r.Run(bg, "long", RunOptions{})
	if lines = g2.r.Problems(bg); len(lines) != 1 || len(lines[0]) > 220 || !strings.HasSuffix(lines[0], "...") {
		t.Errorf("a long error is cut: %q", lines)
	}
}

// reporter is a fake task that says something after each run.
type reporter struct {
	fake
	runs []state.Run
}

func (r *reporter) Report(_ context.Context, run state.Run) { r.runs = append(r.runs, run) }

// A task that reports is told about every run once it is recorded: a dry run, an applied one with its outcomes, a failed plan.
func TestAReporterIsToldAboutEveryRun(t *testing.T) {
	f := &reporter{fake: fake{name: "t", plan: func(context.Context) (Plan, error) { return items(2, 0), nil }}}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	g.kill(t)
	if _, err := g.r.Run(bg, "t", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	os.Remove(g.r.KillSwitch)
	if _, err := g.r.Run(bg, "t", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	f.plan = func(context.Context) (Plan, error) { return Plan{}, errors.New("the registry is down") }
	if _, err := g.r.Run(bg, "t", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(f.runs) != 3 {
		t.Fatalf("runs: %+v", f.runs)
	}
	if r := f.runs[0]; r.Applied || r.Mode != manifest.ModeDryRun || r.ID == 0 || len(r.Items) != 2 || r.Items[0].Outcome != state.ItemPlanned {
		t.Errorf("dry run (kill switch): %+v", r)
	}
	if r := f.runs[1]; !r.Applied || r.Items[1].Outcome != state.ItemDone {
		t.Errorf("applied: %+v", r)
	}
	if r := f.runs[2]; r.Status != state.StatusFailed || !strings.Contains(r.Error, "registry is down") {
		t.Errorf("failed plan: %+v", r)
	}
}
