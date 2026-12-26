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
// finish. An undo is the exception: once begun it is carried to its end. The record says that it has begun, why, and what still stands, so a resume
// finishes an undo that a crash cut short and never turns it round into going forward, but for one case: a step that still stands and must be kept
// (Step.Keep) is done again, and the plan goes forward from it. This is the same for every kind of plan. What differs is who resumes it: the
// decider a promotion or a failback, the backup's next request a receive, Hermes after its start (or the next hermes update) an update or the rollback of
// a pair's copy.
package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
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
	// Redo marks a step whose effect may not survive what interrupted the plan (the lending window lives in memory, a stopped container starts
	// again with the host): a resumed plan that has steps left runs it again before it goes on. It must be safe to run twice, as every step is.
	Redo bool
	// Keep says why the step must not be undone by a later run than the one that did it ("" when it may be): what it began may hold data no other copy
	// has by then. since is when the plan began. It is asked of the steps that would be undone, the one a crash interrupted among them; on an error
	// nothing is undone. nil: the step may always be undone.
	Keep func(ctx context.Context, since time.Time) (string, error)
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
	// Over are the kinds that end what an older plan of this kind left, once done: a promotion that is done says that a failback before it, however
	// it ended, is history and not to be carried on.
	Over []string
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

// ErrPastNoReturn is among the errors of a plan that failed past its point of no return.
var ErrPastNoReturn = errors.New(pastNoReturn)

// pastError marks the error of a plan whose text says so already (a NoReturn from a plan elsewhere).
type pastError struct{ error }

func (e pastError) Unwrap() []error { return []error{e.error, ErrPastNoReturn} }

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
	// ErrNeedsPerson is Continue's answer while the group's last plan of a kind ended in a way no later run may finish: another backup's promotion
	// superseded it, or it has other steps than this build's. No new plan of that kind starts until a person has looked (hermes failover resolve).
	ErrNeedsPerson = errors.New("the last plan has not ended well: a person has to look (hermes failover plans, hermes failover resolve)")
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
	Step   string // the step that failed, of a plan that was undone or whose undo failed in this run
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

// undoingPrefix starts the error text of a running plan whose undo has begun, kept in the plan's own record as degradedPrefix is. The record's Done
// then counts the steps before the one being undone (Runner.undo).
const undoingPrefix = "undoing: "

func encodeUndoing(f Failure) string {
	b, _ := json.Marshal(f)
	return undoingPrefix + string(b)
}

// DecodeUndoing is the failure a running plan is being undone for, from its record's error text (nil while it goes forward).
func DecodeUndoing(errText string) *Failure {
	rest, ok := strings.CutPrefix(errText, undoingPrefix)
	if !ok {
		return nil
	}
	var f Failure
	if json.Unmarshal([]byte(rest), &f) != nil {
		return nil
	}
	return &f
}

// ErrorText is a plan record's error text for a person to read.
func ErrorText(errText string) string {
	if f := DecodeUndoing(errText); f != nil {
		return "being undone: " + f.Err
	}
	return errText
}

// mayRun says why nothing is run or undone now: the kill switch is on, or Hermes is stopping.
func (r *Runner) mayRun(ctx context.Context) error {
	switch {
	case r.KillSwitch != nil && r.KillSwitch():
		return ErrKillSwitch
	case ctx.Err() != nil:
		return fmt.Errorf("%w: %w", ErrStopped, ctx.Err())
	}
	return nil
}

// Run runs a new plan (ID "") or resumes a running one (its recorded ID) to the end. It returns an error without running anything when the
// kill switch is on, when another plan of the group is running, or when the plan to resume does not match its record; otherwise the Result says
// how it ended.
func (r *Runner) Run(ctx context.Context, p Plan) (Result, error) {
	if err := r.mayRun(ctx); err != nil {
		return Result{}, err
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
		if f := DecodeUndoing(running.Error); f != nil {
			stand := standing(*running)
			why, err := keep(ctx, p, stand, running.Created)
			switch {
			case err != nil && ctx.Err() != nil:
				return r.stopped(p, err), nil
			case err != nil: // what cannot be told is no leave to go either way
				return Result{ID: p.ID, Status: state.PlanRunning, Err: err}, nil
			case why == "":
				r.logf("plan %s: carrying on its undo, %d steps left", p.ID, stand)
				return r.undone(context.WithValue(ctx, planKey{}, p.ID), p, start, stand, f.Step, errors.New(f.Err))
			}
			r.logf("plan %s: its undo is not carried on: %s", p.ID, why)
			if err := r.DB.UpdatePlan(ctx, p.ID, start, state.PlanRunning, "", r.now()); err != nil {
				return Result{}, err
			}
		}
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
		if !s.Redo || start == len(p.Steps) {
			continue
		}
		if err := s.Do(ctx); err != nil {
			if ctx.Err() != nil {
				return r.stopped(p, err), nil
			}
			err = fmt.Errorf("redoing step %d (%s) on resuming: %w", i+1, s.Name, err)
			r.logf("plan %s: %v", p.ID, err)
			if committed {
				return r.end(ctx, p, start, state.PlanFailed, fmt.Errorf("%w; %w", err, ErrPastNoReturn))
			}
			return r.undoneUnlessKept(ctx, p, start, start, start+1, running, s.Name, err)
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
				if strings.HasSuffix(err.Error(), pastNoReturn) { // a NoReturn from a plan elsewhere says so already
					err = pastError{err}
				} else {
					err = fmt.Errorf("%w; %w", err, ErrPastNoReturn)
				}
				return r.end(ctx, p, i, state.PlanFailed, err)
			}
			from := i
			if s.UndoFailed {
				from++
			}
			return r.undoneUnlessKept(ctx, p, i, from, min(start+1, from), running, s.Name, err)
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

// Left is what the group's last plan of a kind has left behind.
type Left int

const (
	// LeftNothing: there is none, or it ended: done, or undone.
	LeftNothing Left = iota
	// LeftShort: it stopped short of its point of no return, or its undo failed: what still stands of it can be undone.
	LeftShort
	// LeftBegun: it only goes forward: it passed its point of no return, or what it began may hold data no other copy has (Step.Keep).
	LeftBegun
)

// last is the group's plan of p's kind that is running or, with none, the newest (nil when it has none, or when a done plan of a kind that ends it
// is newer).
func (r *Runner) last(ctx context.Context, p Plan) (*state.Plan, error) {
	recent, err := r.DB.Plans(ctx, p.Group, 20)
	if err != nil {
		return nil, err
	}
	var last *state.Plan
	for i := range recent {
		if recent[i].Kind != p.Kind {
			if last == nil && recent[i].Status == state.PlanDone && slices.Contains(p.Over, recent[i].Kind) {
				return nil, nil
			}
			continue
		}
		if recent[i].Status == state.PlanRunning {
			return &recent[i], nil
		}
		if last == nil {
			last = &recent[i]
		}
	}
	return last, nil
}

// failedUndo finds the undos that failed in the error of a plan that ended failed (undo).
var failedUndo = regexp.MustCompile(`undoing step (\d+) \(`)

// standing is how many of the recorded plan's steps may still stand: those done and, of one a crash left running, the step it was on, doing it or
// undoing it; of one whose undo failed, up to the step that could not be undone (a record of an older Hermes counts the steps done before the undo).
func standing(rec state.Plan) int {
	n := rec.Done
	if rec.Status == state.PlanRunning {
		n++
	} else if m := failedUndo.FindAllStringSubmatch(rec.Error, -1); m != nil {
		n, _ = strconv.Atoi(m[len(m)-1][1])
	}
	return min(n, len(rec.Steps))
}

// keep is why the first n steps of p, begun at since, must not be undone now ("" when they may); an error when that cannot be told, which is no leave
// to undo them.
func keep(ctx context.Context, p Plan, n int, since time.Time) (string, error) {
	for i := n - 1; i >= 0; i-- {
		s := p.Steps[i]
		if s.Keep == nil {
			continue
		}
		why, err := s.Keep(ctx, since)
		if err != nil {
			return "", fmt.Errorf("it cannot be told whether step %d (%s) may be undone: %w", i+1, s.Name, err)
		}
		if why != "" {
			return fmt.Sprintf("step %d (%s) is not undone: %s", i+1, s.Name, why), nil
		}
	}
	return "", nil
}

// Left says what the group's last plan of p's kind left, and its record (nil for none). p is built afresh, as for a resume; ErrNeedsPerson when the
// record cannot be judged by it, or was superseded; another error when it cannot be told now.
func (r *Runner) Left(ctx context.Context, p Plan) (Left, *state.Plan, error) {
	rec, err := r.last(ctx, p)
	if err != nil || rec == nil {
		return LeftNothing, nil, err
	}
	left, _, err := r.left(ctx, p, *rec)
	return left, rec, err
}

func (r *Runner) left(ctx context.Context, p Plan, rec state.Plan) (Left, string, error) {
	switch {
	case rec.Status != state.PlanRunning && rec.Status != state.PlanFailed:
		return LeftNothing, "", nil
	case strings.HasPrefix(rec.Error, supersededPrefix):
		return LeftNothing, "", fmt.Errorf("%w (%s: %s)", ErrNeedsPerson, rec.ID, rec.Error)
	case !slices.Equal(rec.Steps, p.Names()):
		return LeftNothing, "", fmt.Errorf("%w: %w: the %s plan %s has other steps than this one", ErrNeedsPerson, ErrChanged, rec.Status, rec.ID)
	case strings.HasSuffix(rec.Error, pastNoReturn):
		return LeftBegun, "it is past its point of no return", nil
	}
	for _, s := range p.Steps[:min(rec.Done, len(p.Steps))] {
		if s.Commit {
			return LeftBegun, "it is past its point of no return", nil
		}
	}
	why, err := keep(ctx, p, standing(rec), rec.Created)
	switch {
	case err != nil:
		return LeftNothing, "", fmt.Errorf("plan %s: %w", rec.ID, err)
	case why != "":
		return LeftBegun, why, nil
	}
	return LeftShort, "", nil
}

// Abandon undoes what still stands of the group's last plan of p's kind, when that stopped short of its point of no return (LeftShort): the reason
// for it is gone. force undoes it also when a step says it must be kept (a person's word that what it holds may go), never past the point of no
// return.
func (r *Runner) Abandon(ctx context.Context, p Plan, why string, force bool) (Result, error) {
	if err := r.mayRun(ctx); err != nil {
		return Result{}, err
	}
	rec, err := r.last(ctx, p)
	if err != nil {
		return Result{}, err
	}
	if rec == nil {
		return Result{}, errors.New("there is no such plan to undo")
	}
	if force {
		for i := range p.Steps {
			p.Steps[i].Keep = nil
		}
	}
	left, kept, err := r.left(ctx, p, *rec)
	switch {
	case err != nil:
		return Result{}, err
	case left == LeftNothing:
		return Result{}, fmt.Errorf("plan %s ended %s: there is nothing to undo", rec.ID, rec.Status)
	case left == LeftBegun:
		return Result{}, fmt.Errorf("plan %s is not undone: %s", rec.ID, kept)
	}
	r.logf("plan %s: undoing what stands of it: %s", rec.ID, why)
	return r.undoLeft(ctx, p, *rec, errors.New(why))
}

// Withdraw undoes what stands of the recorded plan p.ID, for a caller whose plan ends without its reason to exist (an update of a group that another host
// serves by now): p has the recorded plan's steps, and its undos may do less than those the plan was run with. An undo that fails is not a person's
// here: the plan stays running, being undone, and the caller asks again.
func (r *Runner) Withdraw(ctx context.Context, p Plan, why string) (Result, error) {
	if err := r.mayRun(ctx); err != nil {
		return Result{}, err
	}
	rec, err := r.DB.GetPlan(ctx, p.ID)
	switch {
	case err != nil:
		return Result{}, err
	case rec == nil:
		return Result{}, fmt.Errorf("no plan %s is recorded", p.ID)
	case rec.Kind != p.Kind || !slices.Equal(rec.Steps, p.Names()):
		return Result{}, fmt.Errorf("%w: recorded %s %v, given %s %v", ErrChanged, rec.Kind, rec.Steps, p.Kind, p.Names())
	}
	switch left, kept, err := r.left(ctx, p, *rec); {
	case err != nil:
		return Result{}, err
	case left == LeftNothing:
		return Result{}, fmt.Errorf("plan %s ended %s: there is nothing to undo", rec.ID, rec.Status)
	case left == LeftBegun:
		return Result{}, fmt.Errorf("plan %s is not undone: %s", rec.ID, kept)
	}
	r.logf("plan %s: withdrawing it: %s", rec.ID, why)
	res, err := r.undoLeft(ctx, p, *rec, errors.New(why))
	if err != nil || res.Status != state.PlanFailed {
		return res, err
	}
	kept := context.WithoutCancel(ctx)
	if rec, err = r.DB.GetPlan(kept, p.ID); err == nil && rec != nil {
		err = r.DB.UpdatePlan(kept, p.ID, rec.Done, state.PlanRunning, encodeUndoing(Failure{Step: res.Step, Err: firstLine(rec.Error)}), r.now())
	}
	res.Status, res.Err = state.PlanRunning, errors.Join(res.Err, err)
	return res, nil
}

// undoLeft undoes what stands of a recorded plan, now, and ends it: because of why, or of what its undo had begun for. Not while another plan of the
// group runs, which may be at work on what the undo would change (ErrBusy).
func (r *Runner) undoLeft(ctx context.Context, p Plan, rec state.Plan, why error) (Result, error) {
	if running, err := r.DB.RunningPlan(ctx, p.Group); err != nil {
		return Result{}, err
	} else if running != nil && running.ID != rec.ID {
		return Result{}, fmt.Errorf("%w: %s (%s)", ErrBusy, running.ID, running.Kind)
	}
	p.ID = rec.ID
	step := ""
	if f := DecodeUndoing(rec.Error); f != nil {
		step, why = f.Step, errors.New(f.Err)
	}
	return r.undone(context.WithValue(ctx, planKey{}, rec.ID), p, rec.Done, standing(rec), step, why)
}

// Continue is how the decider carries out a decision of the policy (docs/rollout/failover.md, E4c): a plan of the group a crash left running is resumed; when
// the group's last plan of this kind failed past its point of no return, or what it began may hold data no other copy has, it is carried on from
// the step that failed, never started again (the simulator showed a failback started afresh after the home served moves stale data over it); when
// that plan failed short of it (an undo failed), or its undo was cut short, the undo is finished first, and a new plan starts then; otherwise the
// plan is new. ErrNeedsPerson: see there. p is built afresh each time; its ID is ignored.
func (r *Runner) Continue(ctx context.Context, p Plan) (Result, error) {
	if err := r.mayRun(ctx); err != nil {
		return Result{}, err
	}
	p.ID, p.Named = "", false
	last, err := r.DB.RunningPlan(ctx, p.Group)
	if err != nil {
		return Result{}, err
	}
	if last != nil {
		if last.Kind != p.Kind || DecodeUndoing(last.Error) == nil {
			p.ID = last.ID
			res, err := r.Run(ctx, p)
			if errors.Is(err, ErrChanged) {
				err = fmt.Errorf("%w: %w", ErrNeedsPerson, err)
			}
			return res, err
		}
	} else if last, err = r.last(ctx, p); err != nil {
		return Result{}, err
	} else if last == nil || last.Status != state.PlanFailed {
		return r.Run(ctx, p)
	}
	left, why, err := r.left(ctx, p, *last)
	if err != nil {
		return Result{}, err
	}
	if left == LeftShort {
		r.logf("plan %s: finishing its undo before a new one starts", last.ID)
		if res, err := r.undoLeft(ctx, p, *last, errors.New(firstLine(last.Error))); err != nil || res.Status != state.PlanUndone {
			return res, err
		}
		return r.Run(ctx, p)
	}
	done := last.Done
	if last.Status == state.PlanFailed && !strings.HasSuffix(last.Error, pastNoReturn) {
		done = min(done, max(standing(*last)-1, 0)) // the step whose undo failed may be half undone (some containers stopped): it is done again
	}
	if err := r.DB.UpdatePlan(ctx, last.ID, done, state.PlanRunning, "", r.now()); err != nil {
		return Result{}, err
	}
	r.logf("plan %s: %s; carrying it on from step %d (%s)", last.ID, last.Status, done+1, why)
	p.ID = last.ID
	return r.Run(ctx, p)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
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

// undoneUnlessKept is undone for a run of the plan whose step failed with why: when it is a resumed one (rec), and one of the first earlier steps, which an
// earlier run did or may have begun, must be kept, nothing is undone and the plan stays running, to be carried on again.
func (r *Runner) undoneUnlessKept(ctx context.Context, p Plan, done, stand, earlier int, rec *state.Plan, step string, why error) (Result, error) {
	if rec != nil {
		kept, err := keep(ctx, p, min(earlier, len(p.Steps)), rec.Created)
		if err != nil {
			kept = err.Error()
		}
		if kept != "" {
			r.logf("plan %s: %s", p.ID, kept)
			return Result{ID: p.ID, Status: state.PlanRunning, Err: fmt.Errorf("%w; %s", why, kept)}, nil
		}
	}
	return r.undone(ctx, p, done, stand, step, why)
}

// undone undoes the first stand steps, of which done were completed, because step failed with why ("" when no step did: the plan is given up), and
// ends the plan: undone, or failed when an undo fails. Such a record counts the steps still wholly done, which the one whose undo failed is not,
// and its error names that one (standing).
func (r *Runner) undone(ctx context.Context, p Plan, done, stand int, step string, why error) (Result, error) {
	status, err := state.PlanUndone, why
	if left, uerr := r.undo(ctx, p, stand, step, why); uerr != nil {
		done, status, err = min(done, left-1), state.PlanFailed, errors.Join(why, uerr)
	} else {
		done = 0
	}
	res, rerr := r.end(ctx, p, done, status, err)
	res.Step = step
	return res, rerr
}

// undo undoes the plan's first n steps, newest first. The step that failed is not among them unless it says so (Step.UndoFailed): any other step that fails
// must leave nothing half done that its own undo would have to put back (it is the next step's job to be safe to run again, not the failed one's
// to be undone). It returns how many of the plan's steps still stand, the one whose undo failed among them.
//
// Before each undo the record says that the plan is being undone and why (DecodeUndoing), and counts the steps that are still wholly done, which the
// one being undone is not. A resume so knows that this undo has to run again, and those before it have not run. It goes on while Hermes stops: half
// an undo is neither one state nor the other. A record that cannot be written does not stop it either: what is served matters more.
func (r *Runner) undo(ctx context.Context, p Plan, n int, step string, why error) (int, error) {
	ctx = context.WithoutCancel(ctx)
	for i := n - 1; i >= 0; i-- {
		s := p.Steps[i]
		if s.Undo == nil {
			continue
		}
		if err := r.DB.UpdatePlan(ctx, p.ID, i, state.PlanRunning, encodeUndoing(Failure{Step: step, Err: why.Error()}), r.now()); err != nil {
			r.logf("plan %s: recording that step %d is being undone: %v", p.ID, i+1, err)
		}
		if err := s.Undo(ctx); err != nil {
			err = fmt.Errorf("undoing step %d (%s): %w", i+1, s.Name, err)
			r.logf("plan %s: %v", p.ID, err)
			return i + 1, err
		}
		r.logf("plan %s: undid step %d: %s", p.ID, i+1, s.Name)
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
