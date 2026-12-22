// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// finisher is a fake task that must not be cut off between its steps (tasks.Finisher), with the grace the test gives it.
type finisher struct {
	fake
	grace time.Duration
}

func (f *finisher) Grace() time.Duration { return f.grace }

// stopWhen cancels the returned context once started is closed: Hermes is stopped while the task is in the stage that closes it.
func stopWhen(started <-chan struct{}) context.Context {
	ctx, cancel := context.WithCancel(bg)
	go func() { <-started; cancel() }()
	return ctx
}

// A stop while the run plans is recorded as interrupted, not failed, and is not a problem.
func TestAStopWhilePlanningIsAnInterruption(t *testing.T) {
	started := make(chan struct{})
	f := &fake{name: "prune", plan: func(ctx context.Context) (Plan, error) { close(started); <-ctx.Done(); return Plan{}, ctx.Err() }}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	run, err := g.r.Run(stopWhen(started), "prune", RunOptions{})
	if err != nil || run.Status != state.StatusInterrupted || !strings.Contains(run.Error, "while the run was planning; nothing was changed") {
		t.Fatalf("%+v %v", run, err)
	}
	if f.applied.Load() != 0 {
		t.Error("an interrupted plan is never applied")
	}
	if lines := g.r.Problems(bg); len(lines) != 0 {
		t.Errorf("an interruption is not a problem: %q", lines)
	}
}

// A task that is not a Finisher is left at once when Hermes stops during its apply: the run is interrupted, its items stay planned.
func TestAStopWhileApplyingAnOrdinaryTaskIsAnInterruption(t *testing.T) {
	started := make(chan struct{})
	f := &fake{name: "prune", plan: func(context.Context) (Plan, error) { return items(2, 1), nil },
		apply: func(ctx context.Context, p Plan) ([]Outcome, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	run, err := g.r.Run(stopWhen(started), "prune", RunOptions{})
	if err != nil || run.Status != state.StatusInterrupted || !strings.Contains(run.Error, "while the run was applying") {
		t.Fatalf("%+v %v", run, err)
	}
	for _, it := range run.Items {
		if it.Outcome != state.ItemPlanned {
			t.Errorf("what was done is not known: the items stay planned: %+v", run.Items)
		}
	}
}

// hermes #366: a Finisher's step in progress ends before the run is recorded. Asked to stop (ctx canceled), the task finishes its first item and
// skips the second; the runner waits for it and records those outcomes, as interrupted.
func TestAStopWaitsForAFinishersStepInProgress(t *testing.T) {
	started := make(chan struct{})
	f := &finisher{grace: 5 * time.Second}
	f.name = "update"
	f.plan = func(context.Context) (Plan, error) { return items(2, 0), nil }
	f.apply = func(ctx context.Context, p Plan) ([]Outcome, error) {
		close(started)
		<-ctx.Done()                      // Hermes is stopping: the step in progress carries on
		time.Sleep(50 * time.Millisecond) // and ends after the stop
		return []Outcome{{State: state.ItemDone}, {State: state.ItemSkipped, Err: "not reached: hermes was stopped before b; the next run takes it"}}, nil
	}
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	run, err := g.r.Run(stopWhen(started), "update", RunOptions{})
	if err != nil || run.Status != state.StatusInterrupted || run.Error != "interrupted: hermes was stopped during the run; 1 of 2 objects were not reached, and the next run takes them" {
		t.Fatalf("%+v %v", run, err)
	}
	got, _ := g.db.Run(bg, run.ID)
	if got == nil || got.Items[0].Outcome != state.ItemDone || got.Items[1].Outcome != state.ItemSkipped {
		t.Errorf("the outcomes the task gave are recorded: %+v", got)
	}
	if !strings.Contains(g.logs.text(), "hermes is stopping: waiting up to 5s for the step in progress to end") {
		t.Errorf("the wait is logged: %s", g.logs.text())
	}
	if lines := g.r.Problems(bg); len(lines) != 0 {
		t.Errorf("an interruption that ended cleanly is not a problem: %q", lines)
	}
}

// A Finisher that finished everything despite the stop has an ok run, and one with a failed item a failed run.
func TestAFinisherThatEndsAfterTheStopKeepsItsOwnResult(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		second     string
	}{{"all done", state.StatusOK, state.ItemDone}, {"one failed", state.StatusFailed, state.ItemFailed}} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			f := &finisher{grace: 5 * time.Second}
			f.name = "update"
			f.plan = func(context.Context) (Plan, error) { return items(2, 0), nil }
			f.apply = func(ctx context.Context, p Plan) ([]Outcome, error) {
				close(started)
				<-ctx.Done()
				return []Outcome{{State: state.ItemDone}, {State: tc.second}}, nil
			}
			g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
			if run, err := g.r.Run(stopWhen(started), "update", RunOptions{}); err != nil || run.Status != tc.want {
				t.Fatalf("%+v %v", run, err)
			}
		})
	}
}

// A Finisher whose step does not end within its grace fails the run: it may be half-done, so it shows on /problems until a run succeeds.
func TestAFinisherPastItsGraceFailsTheRun(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	f := &finisher{grace: 50 * time.Millisecond}
	f.name = "update"
	f.plan = func(context.Context) (Plan, error) { return items(1, 0), nil }
	f.apply = func(ctx context.Context, p Plan) ([]Outcome, error) { close(started); <-release; return nil, nil }
	g := newRig(t, Entry{f, cfg(manifest.ModeOn)})
	g.r.Now = func() time.Time { return time.Date(2026, 12, 22, 3, 42, 0, 0, time.UTC) }
	run, err := g.r.Run(stopWhen(started), "update", RunOptions{})
	if err != nil || run.Status != state.StatusFailed || !strings.Contains(run.Error, "did not end within 50ms: what it did is not known") {
		t.Fatalf("%+v %v", run, err)
	}
	if lines := g.r.Problems(bg); len(lines) != 1 || !strings.HasPrefix(lines[0], "task update failed (2026-12-22 03:42 UTC): interrupted: hermes was stopped") {
		t.Errorf("a step that may be half-done is a problem: %q", lines)
	}
}

// The task's timeout is not a stop: a Finisher past its timeout is recorded as a timeout at once, as before, without waiting for its grace.
func TestAFinishersTimeoutDoesNotWaitForItsGrace(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	f := &finisher{grace: time.Hour}
	f.name = "update"
	f.plan = func(context.Context) (Plan, error) { return items(1, 0), nil }
	f.apply = func(ctx context.Context, p Plan) ([]Outcome, error) { <-release; return nil, nil }
	c := cfg(manifest.ModeOn)
	c.Timeout = 50 * time.Millisecond
	g := newRig(t, Entry{f, c})
	begun := time.Now()
	run, err := g.r.Run(bg, "update", RunOptions{})
	if err != nil || run.Status != state.StatusTimeout {
		t.Fatalf("%+v %v", run, err)
	}
	if d := time.Since(begun); d > 5*time.Second {
		t.Errorf("the timeout returned after %v: it waited for the grace", d)
	}
}
