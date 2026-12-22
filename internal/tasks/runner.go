// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Runner runs the tasks of one host.
type Runner struct {
	State      *state.DB
	Entries    []Entry
	KillSwitch string // a file whose existence turns every task into a dry-run, at once
	LockFile   string // held for the length of a run, so the daemon and a hand-started run never overlap
	Now        func() time.Time
	Logf       func(format string, args ...any)

	mu   sync.Mutex
	busy map[string]bool // tasks whose goroutine has not returned yet (one that ignored its timeout)
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) logf(format string, a ...any) {
	if r.Logf != nil {
		r.Logf(format, a...)
	}
}

// Problems collects the /problems lines of every task that reports its condition. A task that is off still reports: low disk is a fact about the disk.
func (r *Runner) Problems(ctx context.Context) []string {
	var out []string
	for _, e := range r.Entries {
		if p, ok := e.Task.(Problemer); ok {
			out = append(out, p.Problems(ctx)...)
		}
		// A task whose last run did not succeed is shown until a run does (a refused plan, a timeout, a failed removal): otherwise a prune that fails every
		// week would only ever be found by reading the history. A run Hermes's own stop interrupted cleanly is not a failure (hermes #366).
		if e.Cfg.Mode != manifest.ModeOff {
			if last, err := r.State.Last(ctx, e.Task.Name()); err == nil && last != nil && last.Status != state.StatusOK && last.Status != state.StatusInterrupted {
				out = append(out, taskFailedLine(*last))
			}
		}
	}
	sort.Strings(out)
	return out
}

func taskFailedLine(r state.Run) string {
	why := r.Error
	if why == "" {
		why = r.Status
	}
	why = strings.Join(strings.Fields(why), " ")
	if len(why) > 160 {
		why = why[:157] + "..."
	}
	return fmt.Sprintf("task %s %s (%s UTC): %s", r.Task, r.Status, r.Finished.Format("2006-01-02 15:04"), why)
}

// killSwitchOn reports whether the kill switch file exists.
func killSwitchOn(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// Entry finds a task by name.
func (r *Runner) Entry(name string) (Entry, bool) {
	for _, e := range r.Entries {
		if e.Task.Name() == name {
			return e, true
		}
	}
	return Entry{}, false
}

// Killed reports whether the kill switch is on.
func (r *Runner) Killed() bool {
	return killSwitchOn(r.KillSwitch)
}

// EffectiveMode is the mode a task would run in right now: its configured mode, except that the kill switch turns "on" into "dry-run".
func (r *Runner) EffectiveMode(cfg Config) string {
	if cfg.Mode == manifest.ModeOn && r.Killed() {
		return manifest.ModeDryRun
	}
	return cfg.Mode
}

// lock takes the cross-process run lock without waiting.
func (r *Runner) lock() (release func(), err error) {
	if r.LockFile == "" {
		return func() {}, nil
	}
	f, err := os.OpenFile(r.LockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { f.Close() }, nil // closing the file releases the lock
}

// Plan builds a task's plan without recording anything or taking the lock: it is read only, and works for a task that is off.
func (r *Runner) Plan(ctx context.Context, name string) (Plan, error) {
	e, ok := r.Entry(name)
	if !ok {
		return Plan{}, ErrUnknownTask
	}
	ctx, cancel := context.WithTimeout(ctx, e.Cfg.Timeout)
	defer cancel()
	var p Plan
	err := r.guarded(ctx, name, func() (err error) { p, err = e.Task.Plan(ctx); return })
	return p, err
}

// Run runs one task once, records it and returns the record. The effective mode decides whether the plan is applied: a scheduled run follows the
// task's mode; a manual run applies only when asked (and never when the task is off or the kill switch is on).
func (r *Runner) Run(ctx context.Context, name string, o RunOptions) (*state.Run, error) {
	e, ok := r.Entry(name)
	if !ok {
		return nil, ErrUnknownTask
	}
	mode := r.EffectiveMode(e.Cfg)
	if e.Cfg.Mode == manifest.ModeOff {
		return nil, ErrOff
	}
	apply := mode == manifest.ModeOn
	if o.Manual {
		apply = o.Apply
		if apply && r.Killed() {
			return nil, ErrKilled
		}
		if !apply {
			mode = manifest.ModeDryRun
		} else {
			mode = manifest.ModeOn
		}
	}
	release, err := r.lock()
	if err != nil {
		return nil, err
	}
	defer release()
	return r.execute(ctx, e, mode, apply, o)
}

func (r *Runner) execute(ctx context.Context, e Entry, mode string, apply bool, o RunOptions) (*state.Run, error) {
	name := e.Task.Name()
	run := state.Run{Task: name, Mode: mode, Applied: apply, Started: r.now(), Manual: o.Manual}
	finish := func(status, errText string) (*state.Run, error) {
		run.Finished, run.Status, run.Error = r.now(), status, errText
		// A canceled or timed out run is still recorded.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		id, err := r.State.RecordRun(rctx, run)
		if err != nil {
			return &run, fmt.Errorf("recording the run: %w", err)
		}
		run.ID = id
		r.logf("task %s", Summary(run))
		if rp, ok := e.Task.(Reporter); ok {
			pctx, pcancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer pcancel()
			rp.Report(pctx, run)
		}
		return &run, nil
	}

	tctx, cancel := context.WithTimeout(ctx, e.Cfg.Timeout)
	defer cancel()

	var plan Plan
	if err := r.guarded(tctx, name, func() (err error) { plan, err = e.Task.Plan(tctx); return }); err != nil {
		if hermesStopped(ctx) {
			return finish(state.StatusInterrupted, "interrupted: hermes was stopped while the run was planning; nothing was changed")
		}
		return finish(statusOf(err), err.Error())
	}
	run.Objects, run.Bytes = len(plan.Items), plan.Bytes()
	for _, it := range plan.Items {
		run.Items = append(run.Items, state.Item{Kind: it.Kind, ID: it.ID, Reason: it.Reason, Bytes: it.Bytes, Outcome: state.ItemPlanned})
	}
	run.Summary = fmt.Sprintf("%s: %d objects, %s", mode, run.Objects, human(run.Bytes))
	if plan.Note != "" {
		run.Summary += "; " + plan.Note
	}
	if !apply {
		return finish(state.StatusOK, "")
	}
	if !(o.Manual && o.Large) {
		if run.Objects > e.Cfg.MaxObjects {
			return finish(state.StatusFailed, fmt.Sprintf("refused: the plan has %d objects, more than the limit of %d (a person can run it by hand with --large)", run.Objects, e.Cfg.MaxObjects))
		}
		if run.Bytes > e.Cfg.MaxBytes {
			return finish(state.StatusFailed, fmt.Sprintf("refused: the plan frees %s, more than the limit of %s (a person can run it by hand with --large)", human(run.Bytes), human(e.Cfg.MaxBytes)))
		}
	}
	if len(plan.Items) == 0 {
		return finish(state.StatusOK, "")
	}

	var outcomes []Outcome
	var grace time.Duration
	if f, ok := e.Task.(Finisher); ok {
		grace = f.Grace()
	}
	if err := r.guardedFor(tctx, name, grace, func() (err error) { outcomes, err = e.Task.Apply(tctx, plan); return }); err != nil {
		// What was done before the error is not known to the framework; the items stay "planned" and the error says why.
		switch {
		case errors.Is(err, errStillApplying):
			// a failure, not an interruption: a step may be half-done (the update task carries such an update on at its next run)
			return finish(state.StatusFailed, fmt.Sprintf("interrupted: hermes was stopped while the run was applying, and the step in progress did not end within %v: what it did is not known; the next run carries on a half-done update", grace))
		case hermesStopped(ctx):
			return finish(state.StatusInterrupted, "interrupted: hermes was stopped while the run was applying; the next run takes what it did not reach")
		}
		return finish(statusOf(err), err.Error())
	}
	failed, skipped := 0, 0
	for i := range run.Items {
		o := Outcome{State: state.ItemFailed, Err: "the task reported no outcome for this item"}
		if i < len(outcomes) {
			o = outcomes[i]
		}
		run.Items[i].Outcome, run.Items[i].Error = o.State, o.Err
		switch o.State {
		case state.ItemFailed:
			failed++
		case state.ItemSkipped:
			skipped++
		}
	}
	if failed > 0 {
		return finish(state.StatusFailed, fmt.Sprintf("%d of %d objects failed", failed, len(plan.Items)))
	}
	if skipped > 0 && ctx.Err() != nil {
		// a Finisher that stopped before its next step because Hermes was stopping
		return finish(state.StatusInterrupted, fmt.Sprintf("interrupted: hermes was stopped during the run; %d of %d objects were not reached, and the next run takes them", skipped, len(plan.Items)))
	}
	return finish(state.StatusOK, "")
}

// hermesStopped reports whether a stage that ended with an error ended because Hermes is stopping: the run's own context (ctx, the scheduler's or the
// command line's) was canceled. The task's timeout ends only the run's inner context, so it is not one. Whatever the task said then is put down to
// the stop: a task that notices a canceled context may wrap it in an error of its own (the update task's plan does).
func hermesStopped(ctx context.Context) bool {
	return ctx.Err() != nil
}

// errStillApplying is what guardedFor returns when Hermes is stopping and the task's step in progress did not end within its grace.
var errStillApplying = errors.New("the step in progress did not end in time")

// guarded runs f in its own goroutine so that a panic fails only this task and a task that ignores its timeout does not hold up the caller. A task
// whose goroutine is still running cannot be started again.
func (r *Runner) guarded(ctx context.Context, name string, f func() error) error {
	return r.guardedFor(ctx, name, 0, f)
}

// guardedFor is guarded, except that when ctx is canceled because Hermes is stopping (context.Canceled; the timeout's DeadlineExceeded still returns
// at once), it waits up to grace for f to return and returns f's own result: a Finisher's step in progress can end. It returns errStillApplying when
// grace passes first.
func (r *Runner) guardedFor(ctx context.Context, name string, grace time.Duration, f func() error) error {
	r.mu.Lock()
	if r.busy == nil {
		r.busy = map[string]bool{}
	}
	if r.busy[name] {
		r.mu.Unlock()
		return fmt.Errorf("the previous run of %s is still running (it did not stop at its timeout)", name)
	}
	r.busy[name] = true
	r.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if p := recover(); p != nil {
				r.logf("task %s panicked: %v\n%s", name, p, debug.Stack())
				err = panicError{p}
			}
			// Free the slot before the result is delivered, so the next stage of the same run never sees it as busy.
			r.mu.Lock()
			delete(r.busy, name)
			r.mu.Unlock()
			done <- err
		}()
		err = f()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	if grace <= 0 || !errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	r.logf("task %s: hermes is stopping: waiting up to %v for the step in progress to end", name, grace)
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		r.logf("task %s: the step in progress did not end within %v", name, grace)
		return errStillApplying
	}
}

type panicError struct{ v any }

func (p panicError) Error() string { return fmt.Sprintf("panic: %v", p.v) }

func statusOf(err error) string {
	var p panicError
	switch {
	case errors.As(err, &p):
		return state.StatusPanic
	case errors.Is(err, context.DeadlineExceeded):
		return state.StatusTimeout
	}
	return state.StatusFailed
}

func human(b int64) string {
	switch {
	case b >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(b)/1e9)
	case b >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(b)/1e6)
	case b >= 1e3:
		return fmt.Sprintf("%.1f kB", float64(b)/1e3)
	}
	return fmt.Sprintf("%d B", b)
}
