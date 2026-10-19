// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package executor runs promotions and failbacks as plans (docs/m4.md, M4d; rule 5: every action is a plan first): ordered steps, each recorded
// in state.db when it completes, so that a plan a crash interrupted is finished from the record and never guessed from the markers.
//
// A step that fails undoes the steps before it, newest first, the way the bash scripts start the services again where they were serving, so the
// data is never left without a running owner (invariant 3). Once a step marked Commit has succeeded there is no going back: a later failure is
// recorded and reported, and the plan stays where it is for a person (the scripts' "unpin the pool by hand").
//
// Steps are code, not data: to resume, the caller builds the plan again for the same group and kind and runs it with the recorded id; the runner
// starts at the first step not recorded as done. That step may have run partly before the crash, so every step must be safe to run again.
package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Step is one step of a plan.
type Step struct {
	Name string
	Do   func(context.Context) error
	// Undo puts back what Do did; nil when there is nothing to put back (a check, a wait).
	Undo func(context.Context) error
	// Commit marks the point of no return: once it has succeeded, a later failure undoes nothing.
	Commit bool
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

// planKey carries the running plan's id in its steps' context.
type planKey struct{}

// PlanID is the id of the plan a step runs in ("" outside a plan): the backup's failback names its receive request after it.
func PlanID(ctx context.Context) string {
	id, _ := ctx.Value(planKey{}).(string)
	return id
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
	ErrKillSwitch = errors.New("the kill switch is on (tasks.off): no plan runs")
	ErrBusy       = errors.New("another plan of this group is running")
	ErrChanged    = errors.New("the plan to resume has other steps than the recorded one")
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
	Status string // state.PlanDone, PlanUndone or PlanFailed
	Err    error  // the step's error (and an undo's, if one failed)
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
		case rec.Status != state.PlanRunning:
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
	ctx = context.WithValue(ctx, planKey{}, p.ID)
	for i := start; i < len(p.Steps); i++ {
		s := p.Steps[i]
		if err := s.Do(ctx); err != nil {
			var nr noReturn
			committed = committed || errors.As(err, &nr)
			err = fmt.Errorf("step %d (%s): %w", i+1, s.Name, err)
			r.logf("plan %s: %v", p.ID, err)
			if committed {
				return r.end(ctx, p, i, state.PlanFailed, fmt.Errorf("%w; past the point of no return, nothing is undone", err))
			}
			if uerr := r.undo(ctx, p, i); uerr != nil {
				return r.end(ctx, p, i, state.PlanFailed, errors.Join(err, uerr))
			}
			return r.end(ctx, p, 0, state.PlanUndone, err)
		}
		committed = committed || s.Commit
		if err := r.DB.UpdatePlan(ctx, p.ID, i+1, state.PlanRunning, "", r.now()); err != nil {
			// the step is done but not recorded: stop here; a resume runs it again, which every step allows
			return Result{ID: p.ID, Status: state.PlanRunning, Err: fmt.Errorf("recording step %d: %w", i+1, err)}, nil
		}
		r.logf("plan %s: step %d of %d done: %s", p.ID, i+1, len(p.Steps), s.Name)
	}
	return r.end(ctx, p, len(p.Steps), state.PlanDone, nil)
}

func stepName(p Plan, i int) string {
	if i < len(p.Steps) {
		return p.Steps[i].Name
	}
	return "none left"
}

// undo undoes the steps before failed, newest first. The failed step is not undone: a step that fails must leave nothing half done that its own
// undo would have to put back (it is the next step's job to be safe to run again, not the failed one's to be undone).
func (r *Runner) undo(ctx context.Context, p Plan, failed int) error {
	for i := failed - 1; i >= 0; i-- {
		s := p.Steps[i]
		if s.Undo == nil {
			continue
		}
		if err := s.Undo(ctx); err != nil {
			err = fmt.Errorf("undoing step %d (%s): %w", i+1, s.Name, err)
			r.logf("plan %s: %v", p.ID, err)
			return err
		}
		r.logf("plan %s: undid step %d: %s", p.ID, i+1, s.Name)
	}
	return nil
}

func (r *Runner) end(ctx context.Context, p Plan, done int, status string, err error) (Result, error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	if uerr := r.DB.UpdatePlan(ctx, p.ID, done, status, text, r.now()); uerr != nil {
		err = errors.Join(err, uerr)
	}
	r.logf("plan %s: %s", p.ID, status)
	return Result{ID: p.ID, Status: status, Err: err}, nil
}
