// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package executor runs promotions and failbacks as plans (docs/rollout/failover.md, M4d; rule 5: every action is a plan first): ordered steps, each recorded
// in state.db when it completes, so that a plan a crash interrupted is finished from the record and never guessed from the markers.
//
// A step that fails undoes the steps before it, newest first, the way the bash scripts start the services again where they were serving, so the
// data is never left without a running owner (invariant 3). Once a step marked Commit has succeeded there is no going back: a later failure is
// recorded and reported, and the plan stays where it is for a person (the scripts' "unpin the pool by hand").
//
// Steps are code, not data: to resume, the caller builds the plan again for the same group and kind and runs it with the recorded id; the runner
// starts at the first step not recorded as done. That step may have run partly before the crash, so every step must be safe to run again.
//
// A plan whose context is cancelled (Hermes stops) is left as a crash leaves it: nothing is undone and its record stays running, for a resume to
// finish. An undo is the exception: once begun it is carried to its end, and recorded step by step, so that a resume knows what still stands.
package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Step is one step of a plan.
type Step struct {
	Name string
	Do   func(context.Context) error
	// Undo puts back what Do did; nil when there is nothing to put back (a check, a wait).
	Undo func(context.Context) error
	// UndoFailed has the step's own Undo run when the step itself fails, before the undo of the steps before it: for a step that can fail with
	// part of its work done (a stop that stopped some of the containers). An Undo that fails ends the plan failed, as any does.
	UndoFailed bool
	// Commit marks the point of no return: once it has succeeded, a later failure undoes nothing.
	Commit bool
	// Optional marks a step that may fail without ending the plan once the point of no return has passed (docs/rollout/failover.md, "A degraded promotion"): the
	// failure is recorded in the plan, the steps after it still run, and the plan ends done with the list of what failed. One service that cannot
	// start must not keep the services behind it down (found 2026-10-22: kutt failed and vaultwarden stayed down 14 minutes). Before the point of
	// no return it changes nothing: a failure undoes the plan as for any step. A NoReturn error is never optional.
	Optional bool
	// Redo marks a step whose effect does not survive a restart of the host that runs the plan (the lending window lives in memory): a resumed
	// plan runs it again before it goes on. It must be safe to run twice, as every step is.
	Redo bool
}

// Plan is a promotion or a failback of one group.
type Plan struct {
	ID string // "" for a new plan; a running plan's id to resume it
	// Named makes ID the new plan's id when no plan has it (the home's receive plan is named after the backup's request, so the same request
	// always means the same plan); a plan recorded under it is resumed while running, and once ended its end is returned without running anything.
	Named bool
	Group string
	Kind  string // promote, failback
	Steps []Step
}

// Names are the steps' names, in order.
func (p Plan) Names() []string {
	out := make([]string, len(p.Steps))
	for i, s := range p.Steps {
		out[i] = s.Name
	}
	return out
}

// Runner runs plans.
type Runner struct {
	DB *state.DB
	// KillSwitch says whether tasks.off is set: no plan starts or resumes while it is.
	KillSwitch func() bool
	Now        func() time.Time
	Logf       func(string, ...any)
}

// pastNoReturn ends the error of a plan that failed past its point of no return; Continue and a named plan asked again carry such a plan on.
const pastNoReturn = "past the point of no return, nothing is undone"

// planKey carries the running plan's id in its steps' context, againKey that the step may have run before.
type (
	planKey  struct{}
	againKey struct{}
)

// PlanID is the id of the plan a step runs in ("" outside a plan): the backup's failback names its receive request after it.
func PlanID(ctx context.Context) string {
	id, _ := ctx.Value(planKey{}).(string)
	return id
}

// Again says whether the running step may have been begun before, by a run of this plan that a restart cut short or that failed at it: what it does
// elsewhere may then be done already, and an answer it does not get now proves nothing.
func Again(ctx context.Context) bool {
	again, _ := ctx.Value(againKey{}).(bool)
	return again
}

// noReturn marks a step's error as past the point of no return.
type noReturn struct{ err error }

func (n noReturn) Error() string { return n.err.Error() }
func (n noReturn) Unwrap() error { return n.err }

// NoReturn makes a step's error end the plan without undoing anything, as a failure after a Commit step does: for a step that learns the point
// of no return was passed elsewhere (the home's receive failed after the home began to serve: starting the backup's copies again would make two
// writers).
func NoReturn(err error) error { return noReturn{err} }

// Errors the runner returns before it runs anything.
var (
	// ErrNeedsPerson is Continue's answer while the group's last plan of a kind failed short of its point of no return (an undo failed): what
	// the hosts hold is not known, and no new plan of that kind starts until a person has looked.
	ErrNeedsPerson = errors.New("the last plan failed and was not undone: a person has to look")
	ErrKillSwitch  = errors.New("the kill switch is on (tasks.off): no plan runs")
	ErrBusy        = errors.New("another plan of this group is running")
	ErrChanged     = errors.New("the plan to resume has other steps than the recorded one")
	// ErrStopped is the error of a plan that was left running because its context was cancelled; it is resumed as after a crash.
	ErrStopped = errors.New("stopped before the plan's end, which is carried on at the next start")
)

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *Runner) logf(f string, a ...any) {
	if r.Logf != nil {
		r.Logf(f, a...)
	}
}

func newID(group, kind string, now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s-%s-%s-%s", group, kind, now.Format("20060102T150405"), hex.EncodeToString(b))
}

// Result is how a plan ended.
type Result struct {
	ID     string
	Status string // state.PlanDone, PlanUndone or PlanFailed; PlanRunning when it was stopped (ErrStopped) or a step could not be recorded
	Err    error  // the step's error (and an undo's, if one failed)
	// Degraded are the optional steps that failed in a plan that is otherwise done: the plan ended, and Repair runs these again.
	Degraded []Failure
	// Repaired are the steps a Repair ran again that succeeded.
	Repaired []string
}

// Failure is an optional step that failed.
type Failure struct {
	Step string `json:"step"`
	Err  string `json:"err"`
}

// degradedPrefix starts the error text of a done plan with failed optional steps: the list is kept in the plan's own record (no schema of its
// own), so a restart resumes with it and Repair finds it.
const degradedPrefix = "degraded: "

func encodeDegraded(f []Failure) string {
	if len(f) == 0 {
		return ""
	}
	b, _ := json.Marshal(f)
	return degradedPrefix + string(b)
}

// DecodeDegraded is the failed optional steps a plan record's error text carries (nil when it carries none).
func DecodeDegraded(errText string) []Failure {
	rest, ok := strings.CutPrefix(errText, degradedPrefix)
	if !ok {
		return nil
	}
	var f []Failure
	if json.Unmarshal([]byte(rest), &f) != nil {
		return nil
	}
	return f
}

// Run runs a new plan (ID "") or resumes a running one (its recorded ID) to the end. It returns an error without running anything when the
// kill switch is on, when another plan of the group is running, or when the plan to resume does not match its record; otherwise the Result says
// how it ended.
func (r *Runner) Run(ctx context.Context, p Plan) (Result, error) {
	if r.KillSwitch != nil && r.KillSwitch() {
		return Result{}, ErrKillSwitch
	}
	running, err := r.DB.RunningPlan(ctx, p.Group)
	if err != nil {
		return Result{}, err
	}
	fresh := p.ID == ""
	if p.Named {
		if p.ID == "" {
			return Result{}, errors.New("a named plan needs its id")
		}
		rec, err := r.DB.GetPlan(ctx, p.ID)
		switch {
		case err != nil:
			return Result{}, err
		case rec == nil:
			fresh = true
		case rec.Group != p.Group || rec.Kind != p.Kind:
			return Result{}, fmt.Errorf("plan %s is a %s of group %s", p.ID, rec.Kind, rec.Group)
		case rec.Status == state.PlanFailed && strings.HasSuffix(rec.Error, pastNoReturn) && rec.Kind == p.Kind && slices.Equal(rec.Steps, p.Names()):
			// asked again: it only goes forward, from the step that failed
			if err := r.DB.UpdatePlan(ctx, rec.ID, rec.Done, state.PlanRunning, "", r.now()); err != nil {
				return Result{}, err
			}
			r.logf("plan %s: failed past its point of no return; carrying it on from step %d", rec.ID, rec.Done+1)
			running = rec
		case rec.Status != state.PlanRunning:
			if rec.Status == state.PlanDone {
				if d := DecodeDegraded(rec.Error); d != nil {
					return Result{ID: rec.ID, Status: rec.Status, Degraded: d}, nil
				}
			}
			var end error
			if rec.Error != "" {
				end = errors.New(rec.Error)
			}
			return Result{ID: rec.ID, Status: rec.Status, Err: end}, nil
		}
	}
	start := 0
	switch {
	case fresh && running != nil:
		return Result{}, fmt.Errorf("%w: %s (%s, %d of %d steps done)", ErrBusy, running.ID, running.Kind, running.Done, len(running.Steps))
	case fresh:
		if p.ID == "" {
			p.ID = newID(p.Group, p.Kind, r.now())
		}
		if err := r.DB.CreatePlan(ctx, state.Plan{ID: p.ID, Group: p.Group, Kind: p.Kind, Steps: p.Names(), Created: r.now()}); err != nil {
			return Result{}, err
		}
		r.logf("plan %s: %d steps: %v", p.ID, len(p.Steps), p.Names())
	case running == nil || running.ID != p.ID:
		return Result{}, fmt.Errorf("plan %s is not running in group %s", p.ID, p.Group)
	case running.Kind != p.Kind || !slices.Equal(running.Steps, p.Names()):
		return Result{}, fmt.Errorf("%w: recorded %s %v, given %s %v", ErrChanged, running.Kind, running.Steps, p.Kind, p.Names())
	default:
		start = running.Done
		r.logf("plan %s: resuming at step %d of %d (%s)", p.ID, start+1, len(p.Steps), stepName(p, start))
	}
	committed := false
	for _, s := range p.Steps[:start] {
		committed = committed || s.Commit
	}
	var failures []Failure // optional steps that failed after the point of no return; a resumed plan keeps what its record says
	if running != nil && start > 0 {
		failures = DecodeDegraded(running.Error)
	}
	ctx = context.WithValue(ctx, planKey{}, p.ID)
	kept := context.WithoutCancel(ctx) // for the records, which must say what was done even while Hermes stops
	for i, s := range p.Steps[:start] {
		if !s.Redo {
			continue
		}
		if err := s.Do(ctx); err != nil {
			if ctx.Err() != nil {
				return r.stopped(p, err), nil
			}
			err = fmt.Errorf("redoing step %d (%s) on resuming: %w", i+1, s.Name, err)
			r.logf("plan %s: %v", p.ID, err)
			if committed {
				return r.end(ctx, p, start, state.PlanFailed, fmt.Errorf("%w; "+pastNoReturn, err))
			}
			return r.undone(ctx, p, start, err)
		}
		r.logf("plan %s: redid step %d: %s", p.ID, i+1, s.Name)
	}
	for i := start; i < len(p.Steps); i++ {
		s := p.Steps[i]
		if ctx.Err() != nil {
			return r.stopped(p, ctx.Err()), nil
		}
		if err := s.Do(context.WithValue(ctx, againKey{}, !fresh && i == start)); err != nil {
			if ctx.Err() != nil {
				return r.stopped(p, fmt.Errorf("step %d (%s): %w", i+1, s.Name, err)), nil
			}
			var nr noReturn
			if s.Optional && committed && !errors.As(err, &nr) {
				failures = append(failures, Failure{Step: s.Name, Err: err.Error()})
				r.logf("plan %s: step %d (%s) failed and the plan goes on, degraded: %v", p.ID, i+1, s.Name, err)
				if uerr := r.DB.UpdatePlan(kept, p.ID, i+1, state.PlanRunning, encodeDegraded(failures), r.now()); uerr != nil {
					return Result{ID: p.ID, Status: state.PlanRunning, Err: fmt.Errorf("recording step %d: %w", i+1, uerr)}, nil
				}
				continue
			}
			committed = committed || errors.As(err, &nr)
			err = fmt.Errorf("step %d (%s): %w", i+1, s.Name, err)
			r.logf("plan %s: %v", p.ID, err)
			if committed {
				if !strings.HasSuffix(err.Error(), pastNoReturn) { // a NoReturn from a plan elsewhere says so already
					err = fmt.Errorf("%w; "+pastNoReturn, err)
				}
				return r.end(ctx, p, i, state.PlanFailed, err)
			}
			from := i
			if s.UndoFailed {
				from++
			}
			return r.undone(ctx, p, from, err)
		}
		committed = committed || s.Commit
		if err := r.DB.UpdatePlan(kept, p.ID, i+1, state.PlanRunning, encodeDegraded(failures), r.now()); err != nil {
			// the step is done but not recorded: stop here; a resume runs it again, which every step allows
			return Result{ID: p.ID, Status: state.PlanRunning, Err: fmt.Errorf("recording step %d: %w", i+1, err)}, nil
		}
		r.logf("plan %s: step %d of %d done: %s", p.ID, i+1, len(p.Steps), s.Name)
	}
	if len(failures) > 0 {
		if uerr := r.DB.UpdatePlan(kept, p.ID, len(p.Steps), state.PlanDone, encodeDegraded(failures), r.now()); uerr != nil {
			return Result{ID: p.ID, Status: state.PlanDone, Degraded: failures, Err: uerr}, nil
		}
		r.logf("plan %s: done, degraded: %d step(s) failed", p.ID, len(failures))
		return Result{ID: p.ID, Status: state.PlanDone, Degraded: failures}, nil
	}
	return r.end(ctx, p, len(p.Steps), state.PlanDone, nil)
}

// Continue is how the decider carries out a decision of the policy (docs/rollout/failover.md, E4c): a plan of the group a crash left running is resumed; when
// the group's last plan of this kind failed past its point of no return, it is carried on from the step that failed, never started again (the
// simulator showed a failback started afresh after the home served moves stale data over it); when that plan failed short of it (an undo
// failed), ErrNeedsPerson; otherwise the plan is new. p is built afresh each time; its ID is ignored.
func (r *Runner) Continue(ctx context.Context, p Plan) (Result, error) {
	p.ID, p.Named = "", false
	running, err := r.DB.RunningPlan(ctx, p.Group)
	if err != nil {
		return Result{}, err
	}
	if running != nil {
		p.ID = running.ID
		return r.Run(ctx, p)
	}
	recent, err := r.DB.Plans(ctx, p.Group, 20)
	if err != nil {
		return Result{}, err
	}
	for _, last := range recent {
		if last.Kind != p.Kind {
			continue
		}
		if last.Status != state.PlanFailed {
			break
		}
		if !slices.Equal(last.Steps, p.Names()) {
			return Result{}, fmt.Errorf("%w: the failed plan %s has other steps than this one", ErrNeedsPerson, last.ID)
		}
		if !strings.HasSuffix(last.Error, pastNoReturn) {
			return Result{}, fmt.Errorf("%w (%s: %s)", ErrNeedsPerson, last.ID, last.Error)
		}
		if err := r.DB.UpdatePlan(ctx, last.ID, last.Done, state.PlanRunning, "", r.now()); err != nil {
			return Result{}, err
		}
		r.logf("plan %s: failed past its point of no return; carrying it on from step %d", last.ID, last.Done+1)
		p.ID = last.ID
		return r.Run(ctx, p)
	}
	return r.Run(ctx, p)
}

// ErrNothingToRepair is Repair's answer when the group's last plan of the kind is not a done plan with failed optional steps.
var ErrNothingToRepair = errors.New("the last plan has no failed optional steps")

// Repair runs again only the optional steps the group's last plan of p's kind failed (a degraded promotion: docs/rollout/failover.md), in the plan's order. A step
// that succeeds leaves the list; one that fails again stays, with its new error. When none is left the plan is no longer degraded. p is built
// afresh from the manifest and must have the steps the record has, as for a resume. Every step is safe to run twice, so a repair that is
// interrupted is simply run again.
func (r *Runner) Repair(ctx context.Context, p Plan) (Result, error) {
	if r.KillSwitch != nil && r.KillSwitch() {
		return Result{}, ErrKillSwitch
	}
	recent, err := r.DB.Plans(ctx, p.Group, 20)
	if err != nil {
		return Result{}, err
	}
	var last *state.Plan
	for i := range recent {
		if recent[i].Kind == p.Kind {
			last = &recent[i]
			break
		}
	}
	if last == nil || last.Status != state.PlanDone {
		return Result{}, ErrNothingToRepair
	}
	failed := DecodeDegraded(last.Error)
	if len(failed) == 0 {
		return Result{}, ErrNothingToRepair
	}
	if !slices.Equal(last.Steps, p.Names()) {
		return Result{}, fmt.Errorf("%w: recorded %v, given %v", ErrChanged, last.Steps, p.Names())
	}
	byName := map[string]string{}
	for _, f := range failed {
		byName[f.Step] = f.Err
	}
	ctx = context.WithValue(ctx, planKey{}, last.ID)
	var remaining []Failure
	var repaired []string
	for _, s := range p.Steps {
		if _, bad := byName[s.Name]; !bad {
			continue
		}
		if err := s.Do(ctx); err != nil {
			r.logf("plan %s: repairing %s failed again: %v", last.ID, s.Name, err)
			remaining = append(remaining, Failure{Step: s.Name, Err: err.Error()})
			continue
		}
		repaired = append(repaired, s.Name)
		r.logf("plan %s: repaired: %s", last.ID, s.Name)
	}
	if err := r.DB.UpdatePlan(ctx, last.ID, last.Done, state.PlanDone, encodeDegraded(remaining), r.now()); err != nil {
		return Result{ID: last.ID, Status: state.PlanDone, Degraded: remaining, Repaired: repaired, Err: err}, nil
	}
	return Result{ID: last.ID, Status: state.PlanDone, Degraded: remaining, Repaired: repaired}, nil
}

func stepName(p Plan, i int) string {
	if i < len(p.Steps) {
		return p.Steps[i].Name
	}
	return "none left"
}

// stopped is the result of a plan whose context was cancelled: its record stays running, at the step it was on.
func (r *Runner) stopped(p Plan, err error) Result {
	r.logf("plan %s: %v (%v)", p.ID, ErrStopped, err)
	return Result{ID: p.ID, Status: state.PlanRunning, Err: fmt.Errorf("%w: %w", ErrStopped, err)}
}

// undone undoes the steps before failed because of why, and ends the plan: undone, or failed when an undo fails.
func (r *Runner) undone(ctx context.Context, p Plan, failed int, why error) (Result, error) {
	if left, err := r.undo(ctx, p, failed, why); err != nil {
		return r.end(ctx, p, left, state.PlanFailed, errors.Join(why, err))
	}
	return r.end(ctx, p, 0, state.PlanUndone, why)
}

// undo undoes the steps before failed, newest first. The failed step is not undone unless it says so (Step.UndoFailed): any other step that fails
// must leave nothing half done that its own undo would have to put back (it is the next step's job to be safe to run again, not the failed one's
// to be undone). It returns how many of the plan's steps still stand, and records that number after each undo, so that a plan a crash cuts short
// here is resumed from what still stands. It goes on while Hermes stops: half an undo is neither one state nor the other.
func (r *Runner) undo(ctx context.Context, p Plan, failed int, why error) (int, error) {
	ctx = context.WithoutCancel(ctx)
	for i := failed - 1; i >= 0; i-- {
		s := p.Steps[i]
		if s.Undo == nil {
			continue
		}
		if err := s.Undo(ctx); err != nil {
			err = fmt.Errorf("undoing step %d (%s): %w", i+1, s.Name, err)
			r.logf("plan %s: %v", p.ID, err)
			return i + 1, err
		}
		r.logf("plan %s: undid step %d: %s", p.ID, i+1, s.Name)
		if err := r.DB.UpdatePlan(ctx, p.ID, i, state.PlanRunning, "being undone: "+why.Error(), r.now()); err != nil {
			r.logf("plan %s: recording that step %d is undone: %v", p.ID, i+1, err)
		}
	}
	return 0, nil
}

func (r *Runner) end(ctx context.Context, p Plan, done int, status string, err error) (Result, error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	if uerr := r.DB.UpdatePlan(context.WithoutCancel(ctx), p.ID, done, status, text, r.now()); uerr != nil {
		err = errors.Join(err, uerr)
	}
	r.logf("plan %s: %s", p.ID, status)
	return Result{ID: p.ID, Status: status, Err: err}, nil
}
