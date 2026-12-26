// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// world records what the steps did, in order.
type world struct {
	did  []string
	fail map[string]error // step or undo name -> its error
}

func (w *world) step(name string, undo bool) Step {
	s := Step{Name: name, Do: func(context.Context) error {
		if err := w.fail[name]; err != nil {
			return err
		}
		w.did = append(w.did, name)
		return nil
	}}
	if undo {
		s.Undo = func(context.Context) error {
			if err := w.fail["undo "+name]; err != nil {
				return err
			}
			w.did = append(w.did, "undo "+name)
			return nil
		}
	}
	return s
}

func runner(t *testing.T) (*Runner, *state.DB) {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 10, 19, 6, 0, 0, 0, time.UTC)
	return &Runner{DB: db, Now: func() time.Time { now = now.Add(time.Second); return now }}, db
}

// promote is group A's promotion as the scripts do it: pin, marker, stop the runner, start the services.
func promote(w *world) Plan {
	return Plan{Group: "a", Kind: "promote", Steps: []Step{
		w.step("pin the atlas pool", true), w.step("set the promoted marker", true), w.step("stop the CI runner", true),
		w.step("start pocket-id", true), w.step("start gitea", true),
	}}
}

func TestAPlanRunsInOrderAndIsRecorded(t *testing.T) {
	r, db := runner(t)
	w := &world{}
	res, err := r.Run(context.Background(), promote(w))
	if err != nil || res.Status != state.PlanDone || res.Err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if strings.Join(w.did, ",") != "pin the atlas pool,set the promoted marker,stop the CI runner,start pocket-id,start gitea" {
		t.Errorf("order: %v", w.did)
	}
	p, _ := db.GetPlan(context.Background(), res.ID)
	if p == nil || p.Done != 5 || p.Status != state.PlanDone || len(p.Steps) != 5 || !strings.HasPrefix(p.ID, "a-promote-20261019T") {
		t.Errorf("record: %+v", p)
	}
}

func TestAFailedStepUndoesTheOnesBefore(t *testing.T) {
	r, db := runner(t)
	w := &world{fail: map[string]error{"start gitea": errors.New("compose up failed")}}
	res, err := r.Run(context.Background(), promote(w))
	if err != nil || res.Status != state.PlanUndone || res.Err == nil || !strings.Contains(res.Err.Error(), "step 5 (start gitea): compose up failed") {
		t.Fatalf("%+v %v", res, err)
	}
	want := "pin the atlas pool,set the promoted marker,stop the CI runner,start pocket-id," +
		"undo start pocket-id,undo stop the CI runner,undo set the promoted marker,undo pin the atlas pool"
	if strings.Join(w.did, ",") != want {
		t.Errorf("undone newest first, the failed step not undone:\n got %v\nwant %s", w.did, want)
	}
	if p, _ := db.GetPlan(context.Background(), res.ID); p.Status != state.PlanUndone || p.Done != 0 || !strings.Contains(p.Error, "compose up failed") {
		t.Errorf("record: %+v", p)
	}
}

// A step that can fail with part of its work done has its own undo run too, first; one that fails leaves the rest for a person, and once the
// point of no return has passed it is not undone either.
func TestAFailedStepThatSaysSoIsUndoneToo(t *testing.T) {
	r, _ := runner(t)
	run := func(w *world, commitBefore bool) Result {
		first, stop := w.step("page up", true), w.step("stop", true)
		first.Commit, stop.UndoFailed = commitBefore, true
		res, err := r.Run(context.Background(), Plan{Group: "a", Kind: "update", Steps: []Step{first, stop, w.step("start", true)}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	broken, gone := errors.New("half stopped"), errors.New("cannot start")
	w := &world{fail: map[string]error{"stop": broken}}
	if res := run(w, false); res.Status != state.PlanUndone || strings.Join(w.did, ",") != "page up,undo stop,undo page up" {
		t.Errorf("%+v: %v", res, w.did)
	}
	w = &world{fail: map[string]error{"stop": broken, "undo stop": gone}}
	if res := run(w, false); res.Status != state.PlanFailed || !errors.Is(res.Err, broken) || !errors.Is(res.Err, gone) || strings.Join(w.did, ",") != "page up" {
		t.Errorf("its undo fails: %+v: %v", res, w.did)
	}
	w = &world{fail: map[string]error{"stop": broken}}
	if res := run(w, true); res.Status != state.PlanFailed || strings.Join(w.did, ",") != "page up" {
		t.Errorf("past the point of no return: %+v: %v", res, w.did)
	}
}

func TestAStepWithoutUndoIsSkippedWhenUndoing(t *testing.T) {
	r, _ := runner(t)
	w := &world{fail: map[string]error{"c": errors.New("no")}}
	r.Run(context.Background(), Plan{Group: "a", Kind: "failback", Steps: []Step{w.step("a", true), w.step("wait for health", false), w.step("c", true)}})
	if strings.Join(w.did, ",") != "a,wait for health,undo a" {
		t.Errorf("%v", w.did)
	}
}

func TestAFailedUndoNeedsAPerson(t *testing.T) {
	r, db := runner(t)
	w := &world{fail: map[string]error{"start gitea": errors.New("compose up failed"), "undo stop the CI runner": errors.New("runner gone")}}
	res, _ := r.Run(context.Background(), promote(w))
	if res.Status != state.PlanFailed || !strings.Contains(res.Err.Error(), "compose up failed") || !strings.Contains(res.Err.Error(), "undoing step 3 (stop the CI runner): runner gone") {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(strings.Join(w.did, ","), "undo pin") {
		t.Errorf("it stops at the undo that failed: %v", w.did)
	}
	if p, _ := db.GetPlan(context.Background(), res.ID); p.Status != state.PlanFailed || p.Done != 2 {
		t.Errorf("the record counts the steps still wholly done: %+v", p)
	}
}

func TestPastThePointOfNoReturnNothingIsUndone(t *testing.T) {
	r, _ := runner(t)
	w := &world{fail: map[string]error{"unpin the atlas pool": errors.New("cloudflare 500")}}
	fb := Plan{Group: "a", Kind: "failback", Steps: []Step{
		w.step("stop the services here", true), w.step("move the data home", false), w.step("start them at home", true),
		{Name: "check the home answers", Do: func(context.Context) error { w.did = append(w.did, "check"); return nil }, Commit: true},
		w.step("unpin the atlas pool", true), w.step("clear the marker", true),
	}}
	res, _ := r.Run(context.Background(), fb)
	if res.Status != state.PlanFailed || !strings.Contains(res.Err.Error(), "past the point of no return") {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(strings.Join(w.did, ","), "undo") {
		t.Errorf("the home serves: nothing is undone: %v", w.did)
	}
}

func TestACrashedPlanIsResumedFromTheRecord(t *testing.T) {
	r, db := runner(t)
	ctx := context.Background()
	w := &world{}
	p := promote(w)
	// it died after step 2: the record says running, 2 done
	p.ID = "a-promote-crashed"
	db.CreatePlan(ctx, state.Plan{ID: p.ID, Group: "a", Kind: "promote", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(ctx, p.ID, 2, state.PlanRunning, "", time.Now())

	// a new plan is refused while it is running
	if _, err := r.Run(ctx, promote(&world{})); !errors.Is(err, ErrBusy) {
		t.Errorf("busy: %v", err)
	}
	// resuming with other steps is refused
	other := promote(w)
	other.ID, other.Steps = p.ID, other.Steps[:3]
	if _, err := r.Run(ctx, other); !errors.Is(err, ErrChanged) {
		t.Errorf("changed: %v", err)
	}
	// and as another kind with the same steps
	other = promote(w)
	other.ID, other.Kind = p.ID, "failback"
	if _, err := r.Run(ctx, other); !errors.Is(err, ErrChanged) {
		t.Errorf("another kind: %v", err)
	}
	res, err := r.Run(ctx, p)
	if err != nil || res.Status != state.PlanDone {
		t.Fatalf("%+v %v", res, err)
	}
	if strings.Join(w.did, ",") != "stop the CI runner,start pocket-id,start gitea" {
		t.Errorf("resumed at step 3: %v", w.did)
	}
	// resuming a plan that is not running is refused
	if _, err := r.Run(ctx, p); err == nil {
		t.Error("done: not resumable")
	}
}

func TestAResumedPlanThatFailsUndoesFromTheStart(t *testing.T) {
	r, db := runner(t)
	ctx := context.Background()
	w := &world{fail: map[string]error{"start gitea": errors.New("no")}}
	p := promote(w)
	p.ID = "a-promote-crashed"
	db.CreatePlan(ctx, state.Plan{ID: p.ID, Group: "a", Kind: "promote", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(ctx, p.ID, 3, state.PlanRunning, "", time.Now())
	res, _ := r.Run(ctx, p)
	// the steps done before the crash are undone too: the record, not this run, says what was done
	want := "start pocket-id,undo start pocket-id,undo stop the CI runner,undo set the promoted marker,undo pin the atlas pool"
	if res.Status != state.PlanUndone || strings.Join(w.did, ",") != want {
		t.Errorf("%+v\n got %v\nwant %s", res, w.did, want)
	}
}

func TestACommitBeforeTheCrashStillHolds(t *testing.T) {
	r, db := runner(t)
	ctx := context.Background()
	w := &world{fail: map[string]error{"c": errors.New("no")}}
	p := Plan{ID: "a-failback-crashed", Group: "a", Kind: "failback", Steps: []Step{w.step("a", true), {Name: "b", Do: func(context.Context) error { return nil }, Commit: true}, w.step("c", true)}}
	db.CreatePlan(ctx, state.Plan{ID: p.ID, Group: "a", Kind: "failback", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(ctx, p.ID, 2, state.PlanRunning, "", time.Now())
	if res, _ := r.Run(ctx, p); res.Status != state.PlanFailed || len(w.did) != 0 {
		t.Errorf("committed before the crash: nothing undone: %+v %v", res, w.did)
	}
}

func TestTheKillSwitchStopsEverything(t *testing.T) {
	r, db := runner(t)
	r.KillSwitch = func() bool { return true }
	w := &world{}
	if _, err := r.Run(context.Background(), promote(w)); !errors.Is(err, ErrKillSwitch) || len(w.did) != 0 {
		t.Errorf("%v %v", err, w.did)
	}
	if ps, _ := db.Plans(context.Background(), "", 10); len(ps) != 0 {
		t.Errorf("nothing recorded: %+v", ps)
	}
}

func TestProgressIsRecordedAfterEachStep(t *testing.T) {
	r, db := runner(t)
	ctx := context.Background()
	var seen []int
	check := func(context.Context) error {
		ps, _ := db.Plans(ctx, "a", 1)
		seen = append(seen, ps[0].Done)
		return nil
	}
	r.Run(ctx, Plan{Group: "a", Kind: "promote", Steps: []Step{{Name: "1", Do: check}, {Name: "2", Do: check}, {Name: "3", Do: check}}})
	if len(seen) != 3 || seen[0] != 0 || seen[1] != 1 || seen[2] != 2 {
		t.Errorf("each step sees the ones before it recorded: %v", seen)
	}
}

func TestResumingAnotherIDIsRefused(t *testing.T) {
	r, db := runner(t)
	ctx := context.Background()
	w := &world{}
	p := promote(w)
	db.CreatePlan(ctx, state.Plan{ID: "a-promote-real", Group: "a", Kind: "promote", Steps: p.Names(), Created: time.Now()})
	p.ID = "a-promote-other"
	if _, err := r.Run(ctx, p); err == nil || !strings.Contains(err.Error(), "is not running") || len(w.did) != 0 {
		t.Errorf("%v %v", err, w.did)
	}
}

func TestANamedPlanIsTheSamePlanEveryTimeItIsAsked(t *testing.T) {
	r, db := runner(t)
	w := &world{fail: map[string]error{"start gitea": errors.New("crash")}}
	p := promote(w)
	p.ID, p.Named, p.Kind = "a-receive-x1", true, "receive"
	// a crash mid-way is simulated by recording the plan as running after its third step
	res, err := r.Run(context.Background(), p)
	if err != nil || res.ID != "a-receive-x1" || res.Status != state.PlanUndone {
		t.Fatalf("created under its name: %+v %v", res, err)
	}
	// asked again once it has ended: its end, nothing run
	w.did = nil
	res, err = r.Run(context.Background(), p)
	if err != nil || res.Status != state.PlanUndone || res.Err == nil || !strings.Contains(res.Err.Error(), "crash") || len(w.did) != 0 {
		t.Errorf("an ended plan: %+v %v %v", res, err, w.did)
	}
	// a running one is resumed
	db.CreatePlan(context.Background(), state.Plan{ID: "a-receive-x2", Group: "a", Kind: "receive", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(context.Background(), "a-receive-x2", 4, state.PlanRunning, "", time.Now())
	delete(w.fail, "start gitea")
	w.did = nil
	p.ID = "a-receive-x2"
	if res, err := r.Run(context.Background(), p); err != nil || res.Status != state.PlanDone || strings.Join(w.did, ",") != "start gitea" {
		t.Errorf("resumed: %+v %v %v", res, err, w.did)
	}
	// another name while one runs: busy
	db.CreatePlan(context.Background(), state.Plan{ID: "a-receive-x3", Group: "a", Kind: "receive", Steps: p.Names(), Created: time.Now()})
	p.ID = "a-receive-x4"
	if _, err := r.Run(context.Background(), p); !errors.Is(err, ErrBusy) {
		t.Errorf("busy: %v", err)
	}
	// a name that is another kind's
	p.ID, p.Kind = "a-receive-x1", "promote"
	if _, err := r.Run(context.Background(), p); err == nil {
		t.Error("another kind under the name")
	}
	r2, _ := runner(t)
	p.ID, p.Kind = "", "receive"
	if _, err := r2.Run(context.Background(), p); err == nil || !strings.Contains(err.Error(), "needs its id") {
		t.Errorf("a named plan without its name: %v", err)
	}
}

func TestAStepKnowsItsPlanAndCanEndItWithoutUndoing(t *testing.T) {
	r, _ := runner(t)
	w := &world{}
	var seen string
	p := Plan{Group: "a", Kind: "failback", Steps: []Step{w.step("stop the copies", true),
		{Name: "ask the home", Do: func(ctx context.Context) error {
			seen = PlanID(ctx)
			return NoReturn(errors.New("the home failed after it served: step 7: no room; " + pastNoReturn))
		}}}}
	res, err := r.Run(context.Background(), p)
	if err != nil || seen != res.ID || seen == "" {
		t.Fatalf("the plan's id in the step: %q %+v %v", seen, res, err)
	}
	if res.Status != state.PlanFailed || strings.Join(w.did, ",") != "stop the copies" || strings.Count(res.Err.Error(), "point of no return") != 1 {
		t.Errorf("nothing undone, a person looks: %+v %v", res, w.did)
	}
	if PlanID(context.Background()) != "" {
		t.Error("outside a plan")
	}
}

func TestAResumedPlanRedoesWhatARestartLost(t *testing.T) {
	r, db := runner(t)
	w := &world{fail: map[string]error{}}
	open := w.step("open the window", true)
	open.Redo = true
	p := Plan{Group: "a", Kind: "failback", Steps: []Step{w.step("stop the copies", true), open, w.step("ask the home", false)}}
	db.CreatePlan(context.Background(), state.Plan{ID: "p1", Group: "a", Kind: "failback", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(context.Background(), "p1", 2, state.PlanRunning, "", time.Now())
	p.ID = "p1"
	if res, err := r.Run(context.Background(), p); err != nil || res.Status != state.PlanDone || strings.Join(w.did, ",") != "open the window,ask the home" {
		t.Errorf("the window is opened again, the stop is not: %+v %v %v", res, err, w.did)
	}
	// nothing left to do: nothing is lost that a step still needs
	db.CreatePlan(context.Background(), state.Plan{ID: "p0", Group: "a", Kind: "failback", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(context.Background(), "p0", 3, state.PlanRunning, "", time.Now())
	w.did, p.ID = nil, "p0"
	if res, err := r.Run(context.Background(), p); err != nil || res.Status != state.PlanDone || len(w.did) != 0 {
		t.Errorf("a plan past its last step only ends: %+v %v %v", res, err, w.did)
	}
	// a redo that fails is a failure where the plan resumed: what was done is undone
	db.CreatePlan(context.Background(), state.Plan{ID: "p2", Group: "a", Kind: "failback", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(context.Background(), "p2", 2, state.PlanRunning, "", time.Now())
	w.did, w.fail["open the window"], p.ID = nil, errors.New("no room"), "p2"
	res, err := r.Run(context.Background(), p)
	if err != nil || res.Status != state.PlanUndone || strings.Join(w.did, ",") != "undo open the window,undo stop the copies" || !strings.Contains(res.Err.Error(), "redoing step 2") {
		t.Errorf("a failed redo: %+v %v %v", res, err, w.did)
	}
}

func TestContinueOnlyGoesForwardPastThePointOfNoReturn(t *testing.T) {
	ctx := context.Background()
	r, _ := runner(t)
	w := &world{fail: map[string]error{"unpin": errors.New("Cloudflare down")}}
	commit := w.step("ask the home", true)
	commit.Commit = true
	plan := func() Plan {
		return Plan{Group: "a", Kind: "failback", Steps: []Step{w.step("stop the copies", true), commit, w.step("unpin", false), w.step("clear the marker", false)}}
	}
	res, err := r.Continue(ctx, plan())
	if err != nil || res.Status != state.PlanFailed {
		t.Fatalf("failed past the commit: %+v %v", res, err)
	}
	// the next decision carries it on from the step that failed: never stops the copies or asks the home again
	delete(w.fail, "unpin")
	w.did = nil
	res2, err := r.Continue(ctx, plan())
	if err != nil || res2.Status != state.PlanDone || res2.ID != res.ID || strings.Join(w.did, ",") != "unpin,clear the marker" {
		t.Errorf("carried on: %+v %v %v", res2, err, w.did)
	}
	// a plan with other steps than the one that failed is not carried on: the record stays as it is
	w.fail["unpin"] = errors.New("Cloudflare down")
	failed, _ := r.Continue(ctx, plan())
	other := Plan{Group: "a", Kind: "failback", Steps: []Step{w.step("stop the copies", true)}}
	if _, err := r.Continue(ctx, other); !errors.Is(err, ErrNeedsPerson) {
		t.Errorf("other steps: %v", err)
	}
	if rec, _ := r.DB.GetPlan(ctx, failed.ID); rec == nil || rec.Status != state.PlanFailed {
		t.Errorf("the failed record is left as it was: %+v", rec)
	}
	delete(w.fail, "unpin")
	r.Continue(ctx, plan())
	// then a new one
	w.did = nil
	if res3, err := r.Continue(ctx, plan()); err != nil || res3.ID == res.ID || res3.Status != state.PlanDone || len(w.did) != 4 {
		t.Errorf("a new plan after one that ended: %+v %v %v", res3, err, w.did)
	}
}

func TestContinueFinishesAFailedUndoThenStartsAfresh(t *testing.T) {
	ctx := context.Background()
	r, db := runner(t)
	w := &world{fail: map[string]error{"start": errors.New("no room"), "undo pin": errors.New("Cloudflare down")}}
	plan := func() Plan {
		return Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("pin", true), w.step("mark", true), w.step("start", true)}}
	}
	res, err := r.Continue(ctx, plan())
	if err != nil || res.Status != state.PlanFailed {
		t.Fatalf("an undo failed: %+v %v", res, err)
	}
	if left, rec, err := r.Left(ctx, plan()); err != nil || left != LeftShort || rec.ID != res.ID {
		t.Errorf("it can be undone: %v %+v %v", left, rec, err)
	}
	// still down: the undo is tried again, from the step it stopped at, and no new plan starts
	w.did = nil
	if again, err := r.Continue(ctx, plan()); err != nil || again.ID != res.ID || again.Status != state.PlanFailed || len(w.did) != 0 {
		t.Errorf("the undo fails again: %+v %v %v", again, err, w.did)
	}
	// another kind is not held back by it
	fb := Plan{Group: "a", Kind: "failback", Steps: []Step{w.step("stop", false)}}
	if res, err := r.Continue(ctx, fb); err != nil || res.Status != state.PlanDone {
		t.Errorf("a failback: %+v %v", res, err)
	}
	// a plan with other steps than the failed one cannot tell what stands
	other := Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("pin", true)}}
	if _, err := r.Continue(ctx, other); !errors.Is(err, ErrNeedsPerson) {
		t.Errorf("other steps: %v", err)
	}
	r.KillSwitch = func() bool { return true }
	if _, err := r.Continue(ctx, plan()); !errors.Is(err, ErrKillSwitch) || len(w.did) != 1 {
		t.Errorf("the kill switch holds an undo too: %v %v", err, w.did)
	}
	r.KillSwitch, w.fail, w.did = nil, nil, nil
	next, err := r.Continue(ctx, plan())
	if err != nil || next.ID == res.ID || next.Status != state.PlanDone || strings.Join(w.did, ",") != "undo pin,pin,mark,start" {
		t.Errorf("undone, then a new plan: %+v %v %v", next, err, w.did)
	}
	if rec, _ := db.GetPlan(ctx, res.ID); rec.Status != state.PlanUndone || rec.Done != 0 {
		t.Errorf("the old record: %+v", rec)
	}
}

// What a promotion started may hold writes no other copy has: a later run does not stop it, it carries the plan on.
func TestAStepToKeepIsNotUndoneLater(t *testing.T) {
	ctx := context.Background()
	runs, healthy := true, false
	began := time.Date(2026, 10, 19, 5, 0, 0, 0, time.UTC)
	plan := func(w *world) Plan {
		start := w.step("start", true)
		start.Keep = func(_ context.Context, since time.Time) (string, error) {
			if !since.Equal(began) {
				t.Errorf("since the plan began: %v", since)
			}
			if runs {
				return "gitea runs here", nil
			}
			return "", nil
		}
		return Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("mark", true), start,
			{Name: "wait", Commit: true, Do: func(context.Context) error {
				if !healthy {
					return errors.New("unhealthy")
				}
				return nil
			}}}}
	}
	for _, rec := range []state.Plan{{Done: 1, Status: state.PlanRunning}, {Done: 2, Status: state.PlanRunning}, {Done: 2, Status: state.PlanFailed, Error: "step 3 (wait): unhealthy\nundoing step 2 (start): docker is gone"}} {
		runs, healthy = true, false
		r, db := runner(t)
		w := &world{}
		db.CreatePlan(ctx, state.Plan{ID: "a-promote-1", Group: "a", Kind: "promote", Steps: plan(w).Names(), Created: began})
		db.UpdatePlan(ctx, "a-promote-1", rec.Done, rec.Status, rec.Error, began)
		what := fmt.Sprintf("%s after %d steps", rec.Status, rec.Done)
		if left, _, err := r.Left(ctx, plan(w)); err != nil || left != LeftBegun {
			t.Errorf("%s: %v %v", what, left, err)
		}
		if _, err := r.Abandon(ctx, plan(w), "the home is back", false); err == nil || !strings.Contains(err.Error(), "gitea runs here") {
			t.Errorf("%s: abandoned: %v", what, err)
		}
		res, err := r.Continue(ctx, plan(w))
		if err != nil || res.ID != "a-promote-1" || res.Status != state.PlanRunning || strings.Contains(strings.Join(w.did, ","), "undo") {
			t.Errorf("%s: it fails again, and stays to be carried on: %+v %v %v", what, res, err, w.did)
		}
		if again := rec.Status == state.PlanFailed || rec.Done == 1; strings.Contains(strings.Join(w.did, ","), "start") != again {
			t.Errorf("%s: a copy that is not wholly started, or half stopped, is started: %v", what, w.did)
		}
		healthy = true
		if res, err := r.Continue(ctx, plan(w)); err != nil || res.ID != "a-promote-1" || res.Status != state.PlanDone || strings.Contains(strings.Join(w.did, ","), "undo") {
			t.Errorf("%s: carried on: %+v %v %v", what, res, err, w.did)
		}
		if left, _, err := r.Left(ctx, plan(w)); err != nil || left != LeftNothing {
			t.Errorf("%s: done: %v %v", what, left, err)
		}
	}
	// a fresh promotion that fails is undone as always, although its copy runs; so is an old one whose copy never ran, or that a person gives up
	r, db := runner(t)
	w := &world{}
	runs, healthy = true, false
	if res, err := r.Continue(ctx, plan(w)); err != nil || res.Status != state.PlanUndone {
		t.Errorf("fresh: %+v %v", res, err)
	}
	for _, force := range []bool{false, true} {
		id := fmt.Sprintf("a-promote-%v", force)
		w.did, runs = nil, force
		db.CreatePlan(ctx, state.Plan{ID: id, Group: "a", Kind: "promote", Steps: plan(w).Names(), Created: began})
		db.UpdatePlan(ctx, id, 1, state.PlanRunning, "", began)
		if res, err := r.Abandon(ctx, plan(w), "why", force); err != nil || res.ID != id || res.Status != state.PlanUndone || strings.Join(w.did, ",") != "undo start,undo mark" {
			t.Errorf("force %v: with the step it was on: %+v %v %v", force, res, err, w.did)
		}
	}
	// past the point of no return nothing is undone, not even by a person
	db.CreatePlan(ctx, state.Plan{ID: "p", Group: "a", Kind: "promote", Steps: plan(w).Names(), Created: began})
	db.UpdatePlan(ctx, "p", 3, state.PlanRunning, "", began)
	if _, err := r.Abandon(ctx, plan(w), "why", true); err == nil {
		t.Error("abandoned past its point of no return")
	}
}

// A plan that failed is not carried on once a newer plan of the other direction is done: a failback left past its point of no return belongs to a
// promotion that is over, and going on with it would skip moving the data home.
func TestANewerPlanOfTheOtherDirectionEndsWhatAnOlderOneLeft(t *testing.T) {
	ctx := context.Background()
	r, db := runner(t)
	w := &world{}
	p := Plan{Group: "a", Kind: "failback", Over: []string{"promote"}, Steps: []Step{w.step("move the data", true), w.step("point home", true)}}
	add := func(id, kind, status, errText string, done, at int, steps ...string) {
		db.CreatePlan(ctx, state.Plan{ID: id, Group: "a", Kind: kind, Steps: steps, Created: time.Unix(int64(at), 0)})
		db.UpdatePlan(ctx, id, done, status, errText, time.Unix(int64(at), 0))
	}
	add("old", "failback", state.PlanFailed, "step 2: Cloudflare down; "+pastNoReturn, 1, 100, p.Names()...)
	add("undone", "promote", state.PlanUndone, "no room", 0, 200, "start")
	if left, rec, err := r.Left(ctx, p); err != nil || left != LeftBegun || rec.ID != "old" {
		t.Errorf("a promotion that was undone changed nothing: %v %+v %v", left, rec, err)
	}
	add("new", "promote", state.PlanDone, "", 1, 300, "start")
	if left, rec, err := r.Left(ctx, p); err != nil || left != LeftNothing || rec != nil {
		t.Errorf("%v %+v %v", left, rec, err)
	}
	if res, err := r.Continue(ctx, p); err != nil || res.ID == "old" || strings.Join(w.did, ",") != "move the data,point home" {
		t.Errorf("a failback of its own: %+v %v %v", res, err, w.did)
	}
}

// A promotion another backup's newer one superseded is a person's: finishing its undo would remove the marker that protects the writes it holds.
func TestASupersededPlanIsLeftToAPerson(t *testing.T) {
	ctx := context.Background()
	r, db := runner(t)
	w := &world{}
	p := Plan{Group: "c", Kind: "promote", Steps: []Step{w.step("mark", true), w.step("start", true)}}
	db.CreatePlan(ctx, state.Plan{ID: "c-promote-1", Group: "c", Kind: "promote", Steps: p.Names(), Created: time.Unix(1, 0)})
	db.UpdatePlan(ctx, "c-promote-1", 1, state.PlanFailed, "superseded by atlas's promotion: a person reconciles", time.Unix(2, 0))
	if _, err := r.Continue(ctx, p); !errors.Is(err, ErrNeedsPerson) {
		t.Errorf("continue: %v", err)
	}
	if _, err := r.Abandon(ctx, p, "why", false); !errors.Is(err, ErrNeedsPerson) {
		t.Errorf("abandon: %v", err)
	}
	if len(w.did) != 0 {
		t.Errorf("nothing is run or undone: %v", w.did)
	}
}

func TestContinueResumesARunningPlan(t *testing.T) {
	ctx := context.Background()
	r, db := runner(t)
	w := &world{}
	p := Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("pin", true), w.step("start", true)}}
	db.CreatePlan(ctx, state.Plan{ID: "crashed", Group: "a", Kind: "promote", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(ctx, "crashed", 1, state.PlanRunning, "", time.Now())
	p.ID = "ignored"
	if res, err := r.Continue(ctx, p); err != nil || res.ID != "crashed" || strings.Join(w.did, ",") != "start" {
		t.Errorf("%+v %v %v", res, err, w.did)
	}
}

func TestANamedPlanAskedAgainCarriesOnPastItsPointOfNoReturn(t *testing.T) {
	ctx := context.Background()
	r, _ := runner(t)
	w := &world{fail: map[string]error{"start the rest": errors.New("no room")}}
	first := w.step("start pocket-id", true)
	first.Commit = true
	p := Plan{ID: "a-receive-x", Named: true, Group: "a", Kind: "receive", Steps: []Step{first, w.step("start the rest", true)}}
	if res, _ := r.Run(ctx, p); res.Status != state.PlanFailed || !strings.HasSuffix(res.Err.Error(), pastNoReturn) {
		t.Fatalf("%+v", res)
	}
	delete(w.fail, "start the rest")
	w.did = nil
	if res, err := r.Run(ctx, p); err != nil || res.Status != state.PlanDone || strings.Join(w.did, ",") != "start the rest" {
		t.Errorf("asked again, it goes on from the step that failed: %+v %v %v", res, err, w.did)
	}
}

// tail is group A's promotion with its services after the point of no return optional, as failback.PromotePlan builds it.
func tail(w *world) Plan {
	commit := w.step("wait for pocket-id to be healthy", false)
	commit.Commit = true
	steps := []Step{w.step("pin the atlas pool", true), w.step("start pocket-id", true), commit}
	for _, svc := range []string{"gitea", "kutt", "memos", "vaultwarden"} {
		st := w.step("start "+svc, false)
		st.Optional = true
		steps = append(steps, st)
	}
	return Plan{Group: "a", Kind: "promote", Steps: steps}
}

func TestAnOptionalStepThatFailsAfterThePointOfNoReturnDoesNotStopTheRest(t *testing.T) {
	r, db := runner(t)
	w := &world{fail: map[string]error{"start kutt": errors.New("failed to read dockerfile")}}
	res, err := r.Run(context.Background(), tail(w))
	if err != nil || res.Status != state.PlanDone || res.Err != nil {
		t.Fatalf("a degraded plan is done: %+v %v", res, err)
	}
	if strings.Join(w.did, ",") != "pin the atlas pool,start pocket-id,wait for pocket-id to be healthy,start gitea,start memos,start vaultwarden" {
		t.Errorf("the services after kutt still started: %v", w.did)
	}
	if len(res.Degraded) != 1 || res.Degraded[0].Step != "start kutt" || !strings.Contains(res.Degraded[0].Err, "dockerfile") {
		t.Errorf("the failure is named: %+v", res.Degraded)
	}
	p, _ := db.GetPlan(context.Background(), res.ID)
	if p.Status != state.PlanDone || p.Done != 7 || len(DecodeDegraded(p.Error)) != 1 {
		t.Errorf("recorded done, all seven steps counted, with the list: %+v", p)
	}
}

func TestOptionalChangesNothingBeforeThePointOfNoReturn(t *testing.T) {
	r, _ := runner(t)
	w := &world{fail: map[string]error{"start pocket-id": errors.New("no image")}}
	p := tail(w)
	p.Steps[1].Optional = true // an optional step before the commit is still a failure that undoes the plan
	res, err := r.Run(context.Background(), p)
	if err != nil || res.Status != state.PlanUndone || len(res.Degraded) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if strings.Join(w.did, ",") != "pin the atlas pool,undo pin the atlas pool" {
		t.Errorf("undone as always: %v", w.did)
	}
}

func TestAStepThatIsNotOptionalStillEndsAPlanPastThePointOfNoReturn(t *testing.T) {
	r, _ := runner(t)
	w := &world{fail: map[string]error{"start memos": errors.New("boom")}}
	p := tail(w)
	for i := range p.Steps {
		if p.Steps[i].Name == "start memos" {
			p.Steps[i].Optional = false
		}
	}
	res, _ := r.Run(context.Background(), p)
	if res.Status != state.PlanFailed || res.Err == nil || !strings.HasSuffix(res.Err.Error(), pastNoReturn) {
		t.Errorf("as before: %+v", res)
	}
	// and a NoReturn error from an optional step is not skipped either
	w2 := &world{}
	p2 := tail(w2)
	bad := Step{Name: "start vaultwarden", Optional: true, Do: func(context.Context) error { return NoReturn(errors.New("the home serves")) }}
	p2.Steps[len(p2.Steps)-1] = bad
	r2, _ := runner(t)
	if res, _ := r2.Run(context.Background(), p2); res.Status != state.PlanFailed {
		t.Errorf("a NoReturn is never optional: %+v", res)
	}
}

func TestAResumedPlanKeepsTheFailuresItAlreadyRecorded(t *testing.T) {
	r, db := runner(t)
	ctx := context.Background()
	w := &world{}
	p := tail(w)
	// the plan died after step 5 (kutt failed, recorded), and is resumed
	if err := db.CreatePlan(ctx, state.Plan{ID: "a-promote-x", Group: "a", Kind: "promote", Steps: p.Names(), Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdatePlan(ctx, "a-promote-x", 5, state.PlanRunning, encodeDegraded([]Failure{{Step: "start kutt", Err: "old failure"}}), time.Now()); err != nil {
		t.Fatal(err)
	}
	p.ID = "a-promote-x"
	res, err := r.Run(ctx, p)
	if err != nil || res.Status != state.PlanDone || len(res.Degraded) != 1 || res.Degraded[0].Err != "old failure" {
		t.Fatalf("the earlier failure is not forgotten: %+v %v", res, err)
	}
	if strings.Join(w.did, ",") != "start memos,start vaultwarden" {
		t.Errorf("only the steps after the crash ran: %v", w.did)
	}
}

func TestRepairRunsOnlyTheFailedStepsAndClearsWhatSucceeds(t *testing.T) {
	r, db := runner(t)
	ctx := context.Background()
	w := &world{fail: map[string]error{"start kutt": errors.New("no dockerfile"), "start memos": errors.New("no network")}}
	res, _ := r.Run(ctx, tail(w))
	if len(res.Degraded) != 2 {
		t.Fatalf("%+v", res)
	}
	w.did = nil
	delete(w.fail, "start memos") // memos can start now; kutt still cannot
	res, err := r.Repair(ctx, tail(w))
	if err != nil || len(res.Degraded) != 1 || res.Degraded[0].Step != "start kutt" || !strings.Contains(res.Degraded[0].Err, "dockerfile") {
		t.Fatalf("memos is repaired, kutt is not: %+v %v", res, err)
	}
	if strings.Join(w.did, ",") != "start memos" {
		t.Errorf("only the failed steps were run again, and only the one that could: %v", w.did)
	}
	p, _ := db.GetPlan(ctx, res.ID)
	if p.Status != state.PlanDone || len(DecodeDegraded(p.Error)) != 1 {
		t.Errorf("the record keeps what is still failed: %+v", p)
	}
	delete(w.fail, "start kutt")
	res, err = r.Repair(ctx, tail(w))
	if err != nil || len(res.Degraded) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if p, _ := db.GetPlan(ctx, res.ID); p.Error != "" || p.Status != state.PlanDone {
		t.Errorf("nothing left: the plan is no longer degraded: %+v", p)
	}
	if _, err := r.Repair(ctx, tail(w)); !errors.Is(err, ErrNothingToRepair) {
		t.Errorf("nothing to repair now: %v", err)
	}
}

func TestRepairRefusesWhatItCannotRepairSafely(t *testing.T) {
	r, _ := runner(t)
	ctx := context.Background()
	w := &world{}
	if _, err := r.Repair(ctx, tail(w)); !errors.Is(err, ErrNothingToRepair) {
		t.Errorf("no plan at all: %v", err)
	}
	w.fail = map[string]error{"start kutt": errors.New("x")}
	r.Run(ctx, tail(w))
	other := tail(w)
	other.Steps = other.Steps[:len(other.Steps)-1] // a manifest that changed since
	if _, err := r.Repair(ctx, other); !errors.Is(err, ErrChanged) {
		t.Errorf("other steps than the record: %v", err)
	}
	r.KillSwitch = func() bool { return true }
	if _, err := r.Repair(ctx, tail(w)); !errors.Is(err, ErrKillSwitch) {
		t.Errorf("the kill switch stops a repair too: %v", err)
	}
	// a failed plan is not repaired: that is for a person
	r.KillSwitch = nil
	r2, _ := runner(t)
	w2 := &world{fail: map[string]error{"start gitea": errors.New("boom")}}
	p := tail(w2)
	p.Steps[3].Optional = false
	r2.Run(ctx, p)
	if _, err := r2.Repair(ctx, tail(w2)); !errors.Is(err, ErrNothingToRepair) {
		t.Errorf("a failed plan is not a degraded one: %v", err)
	}
}

func TestANamedPlanAskedAgainReportsItsDegradedEnd(t *testing.T) {
	r, _ := runner(t)
	w := &world{fail: map[string]error{"start kutt": errors.New("x")}}
	p := tail(w)
	p.ID, p.Named = "a-promote-named", true
	if res, _ := r.Run(context.Background(), p); res.Status != state.PlanDone || len(res.Degraded) != 1 {
		t.Fatalf("%+v", res)
	}
	res, err := r.Run(context.Background(), p)
	if err != nil || res.Status != state.PlanDone || res.Err != nil || len(res.Degraded) != 1 {
		t.Errorf("asked again: its end, degraded, not an error: %+v %v", res, err)
	}
}

func TestAFailureIsStillRecordedAfterLaterStepsSucceedAndThePlanCrashes(t *testing.T) {
	r, db := runner(t)
	ctx := context.Background()
	w := &world{fail: map[string]error{"start kutt": errors.New("no dockerfile")}}
	p := tail(w)
	last := len(p.Steps) - 1
	crash := p.Steps[last]
	p.Steps[last] = Step{Name: crash.Name, Optional: true, Do: func(context.Context) error { panic("the host died") }}
	func() {
		defer func() { _ = recover() }()
		r.Run(ctx, p)
	}()
	running, _ := db.RunningPlan(ctx, "a")
	if running == nil || running.Done != 6 || len(DecodeDegraded(running.Error)) != 1 {
		t.Fatalf("after the crash the record still has kutt's failure although memos succeeded after it: %+v", running)
	}
	// resumed with a working last step: the plan ends done, still degraded by kutt
	p.ID = running.ID
	p.Steps[last] = crash
	res, err := r.Run(ctx, p)
	if err != nil || res.Status != state.PlanDone || len(res.Degraded) != 1 || res.Degraded[0].Step != "start kutt" {
		t.Fatalf("%+v %v", res, err)
	}
}

// A crash in the middle of an undo leaves a plan that is undone further, never carried forward: the undo that ran then runs again, and the end
// says what failed.
func TestAnInterruptedUndoIsFinishedNotTurnedRound(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, crash string // the undo the crash falls in
		undoFailed  bool   // whether the failed step is undone too
		want        string
	}{
		{"in the first undo", "undo stop", false, "undo stop,undo page up"},
		{"in a later undo", "undo page up", false, "undo page up"},
		{"in the failed step's own", "undo start", true, "undo start,undo stop,undo page up"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, db := runner(t)
			w := &world{fail: map[string]error{"start": errors.New("no such image")}}
			var steps []Step
			for _, n := range []string{"page up", "stop", "start"} {
				s := w.step(n, true)
				undo := s.Undo
				s.Undo = func(ctx context.Context) error {
					if c.crash == "undo "+n {
						panic("crash")
					}
					return undo(ctx)
				}
				s.UndoFailed = n == "start" && c.undoFailed
				steps = append(steps, s)
			}
			p := Plan{ID: "p1", Named: true, Group: "a", Kind: "update", Steps: steps}
			func() {
				defer func() { _ = recover() }()
				_, _ = r.Run(ctx, p)
			}()
			rec, _ := db.GetPlan(ctx, "p1")
			if rec.Status != state.PlanRunning || DecodeUndoing(rec.Error) == nil {
				t.Fatalf("the record says the undo has begun: %+v", rec)
			}
			c.crash, w.did, w.fail = "", nil, nil
			res, err := r.Run(ctx, p)
			if err != nil || res.Status != state.PlanUndone || res.Err == nil || !strings.Contains(res.Err.Error(), "step 3 (start): no such image") {
				t.Errorf("%+v %v", res, err)
			}
			if got := strings.Join(w.did, ","); got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
			if rec, _ := db.GetPlan(ctx, "p1"); rec.Status != state.PlanUndone || rec.Done != 0 || strings.HasPrefix(rec.Error, undoingPrefix) {
				t.Errorf("record: %+v", rec)
			}
		})
	}
	// an undo that fails when it is carried on ends the plan failed, with both reasons
	r, db := runner(t)
	w := &world{fail: map[string]error{"undo stop": errors.New("no docker")}}
	p := Plan{ID: "p1", Named: true, Group: "a", Kind: "update", Steps: []Step{w.step("page up", true), w.step("stop", true), w.step("start", true)}}
	db.CreatePlan(ctx, state.Plan{ID: "p1", Group: "a", Kind: "update", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(ctx, "p1", 1, state.PlanRunning, encodeUndoing(Failure{Step: "start", Err: "no such image"}), time.Now())
	if res, err := r.Run(ctx, p); err != nil || res.Status != state.PlanFailed || !strings.Contains(res.Err.Error(), "no such image") || !strings.Contains(res.Err.Error(), "no docker") {
		t.Errorf("%+v %v", res, err)
	}
	if DecodeUndoing("undoing: {") != nil || DecodeUndoing("") != nil {
		t.Error("nothing to read")
	}
}

// Hermes stopping (its context cancelled) leaves the plan as a crash does: nothing is undone, the record stays running where it was, and a resume
// finishes it with every step in force, the promoted marker too.
func TestAStoppedPlanIsLeftToBeResumed(t *testing.T) {
	r, db := runner(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	home := t.TempDir()
	marker := func() bool { _, err := os.Stat(filepath.Join(home, "PROMOTED")); return err == nil }
	w := &world{}
	plan := func(start func(context.Context) error) Plan {
		return Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("point the target", true), (&Steps{Home: home}).SetMarker("PROMOTED"),
			{Name: "start gitea", Do: start, UndoFailed: true, Commit: true, Undo: func(context.Context) error { w.did = append(w.did, "undo start"); return nil }}}}
	}
	res, err := r.Run(ctx, plan(func(ctx context.Context) error { stop(); return ctx.Err() })) // docker compose is killed by the stop
	if err != nil || res.Status != state.PlanRunning || !errors.Is(res.Err, ErrStopped) {
		t.Fatalf("%+v %v", res, err)
	}
	if strings.Join(w.did, ",") != "point the target" || !marker() {
		t.Errorf("nothing is undone: %v, marker %v", w.did, marker())
	}
	if rec, _ := db.GetPlan(context.Background(), res.ID); rec.Status != state.PlanRunning || rec.Done != 2 || rec.Error != "" {
		t.Errorf("the record is as it was: %+v", rec)
	}
	if _, err := r.Run(ctx, Plan{Group: "z", Kind: "promote", Steps: []Step{w.step("x", false)}}); err == nil {
		t.Error("no plan starts while Hermes stops")
	}
	// the marker is made sure of before the copies start, whatever happened to it in between
	os.Remove(filepath.Join(home, "PROMOTED"))
	saw := false
	res2, err := r.Continue(context.Background(), plan(func(context.Context) error { saw = marker(); return nil }))
	if err != nil || res2.ID != res.ID || res2.Status != state.PlanDone || !saw || strings.Join(w.did, ",") != "point the target" {
		t.Errorf("resumed: %+v %v, marker before the start %v, %v", res2, err, saw, w.did)
	}
}

// A stop between two steps records the one that was done and starts no other.
func TestAStepThatEndsAsHermesStopsIsRecorded(t *testing.T) {
	r, db := runner(t)
	ctx, stop := context.WithCancel(context.Background())
	w := &world{}
	res, err := r.Run(ctx, Plan{Group: "a", Kind: "promote", Steps: []Step{
		{Name: "start", Do: func(context.Context) error { stop(); return nil }}, w.step("next", true)}})
	if err != nil || res.Status != state.PlanRunning || !errors.Is(res.Err, ErrStopped) || len(w.did) != 0 {
		t.Fatalf("%+v %v %v", res, err, w.did)
	}
	if rec, _ := db.GetPlan(context.Background(), res.ID); rec.Status != state.PlanRunning || rec.Done != 1 {
		t.Errorf("%+v", rec)
	}
}

// An undo that has begun is carried to its end although Hermes stops, and its progress is recorded: a crash in it resumes from what still stands.
func TestAnUndoGoesOnWhileHermesStopsAndIsRecorded(t *testing.T) {
	r, db := runner(t)
	ctx, stop := context.WithCancel(context.Background())
	var id string
	var seen []int
	look := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		id = PlanID(ctx)
		rec, _ := db.GetPlan(context.Background(), id)
		seen = append(seen, rec.Done)
		return nil
	}
	ok := func(context.Context) error { return nil }
	res, err := r.Run(ctx, Plan{Group: "a", Kind: "promote", Steps: []Step{{Name: "a", Do: ok, Undo: look},
		{Name: "b", Do: ok, Undo: func(c context.Context) error { stop(); return look(c) }}, {Name: "c", Do: func(context.Context) error { return errors.New("no") }}}})
	if err != nil || res.Status != state.PlanUndone || len(seen) != 2 || seen[0] != 1 || seen[1] != 0 {
		t.Errorf("%+v %v, done as each undo began: %v", res, err, seen)
	}
	if rec, _ := db.GetPlan(context.Background(), id); rec.Status != state.PlanUndone || rec.Done != 0 {
		t.Errorf("%+v", rec)
	}
}

// A copy whose stop was cut short, by a crash or a failure, may be half stopped: a promotion that goes on starts it again before it waits for it.
func TestAStepWhoseUndoDidNotEndIsDoneAgain(t *testing.T) {
	ctx := context.Background()
	// also when it is resumed by its id; nothing at all happens while it cannot be told whether the step must be kept
	r, db := runner(t)
	w := &world{}
	start := w.step("start", true)
	unknown := errors.New("docker does not answer")
	start.Keep = func(context.Context, time.Time) (string, error) { return "it ran here", unknown }
	p := Plan{ID: "p1", Group: "a", Kind: "promote", Steps: []Step{w.step("mark", true), start, w.step("wait", false)}}
	db.CreatePlan(ctx, state.Plan{ID: "p1", Group: "a", Kind: "promote", Steps: p.Names(), Created: time.Now()})
	db.UpdatePlan(ctx, "p1", 1, state.PlanRunning, encodeUndoing(Failure{Step: "wait", Err: "not healthy"}), time.Now())
	if res, err := r.Run(ctx, p); err != nil || res.Status != state.PlanRunning || !errors.Is(res.Err, unknown) || len(w.did) != 0 {
		t.Errorf("%+v %v %v", res, err, w.did)
	}
	unknown = nil
	if res, err := r.Run(ctx, p); err != nil || res.Status != state.PlanDone || strings.Join(w.did, ",") != "start,wait" {
		t.Errorf("%+v %v %v", res, err, w.did)
	}
	for _, crash := range []bool{false, true} {
		r, _ := runner(t)
		running, healthy := false, false
		var starts int
		plan := func() Plan {
			return Plan{Group: "a", Kind: "promote", Steps: []Step{{Name: "start", Do: func(context.Context) error { running = true; starts++; return nil },
				Undo: func(context.Context) error {
					running = false
					if crash {
						panic("the host dies")
					}
					return errors.New("docker is gone")
				}, Keep: func(context.Context, time.Time) (string, error) { return "it ran here", nil }},
				{Name: "wait", Commit: true, Do: func(context.Context) error {
					if !running || !healthy {
						return errors.New("not healthy")
					}
					return nil
				}}}}
		}
		func() {
			defer func() { _ = recover() }()
			r.Continue(ctx, plan())
		}()
		healthy = true
		if res, err := r.Continue(ctx, plan()); err != nil || res.Status != state.PlanDone || starts != 2 {
			t.Errorf("crash %v: %+v %v, started %d times", crash, res, err, starts)
		}
	}
}

func TestAResumedStepKnowsItMayHaveRunBefore(t *testing.T) {
	r, db := runner(t)
	var again []bool
	note := func(ctx context.Context) error { again = append(again, Again(ctx)); return nil }
	p := Plan{Group: "a", Kind: "failback", Steps: []Step{{Name: "a", Do: note}, {Name: "b", Do: note}, {Name: "c", Do: note}}}
	db.CreatePlan(context.Background(), state.Plan{ID: "a-failback-1", Group: "a", Kind: "failback", Steps: p.Names(), Created: time.Unix(1, 0)})
	db.UpdatePlan(context.Background(), "a-failback-1", 1, state.PlanRunning, "", time.Unix(2, 0))
	r.Continue(context.Background(), p)
	r.Continue(context.Background(), p)
	if fmt.Sprint(again) != "[true false false false false]" {
		t.Errorf("only the step a resume begins with: %v", again)
	}
}

// The decider's next try at a plan whose undo a crash cut short finishes that undo, from the step it was in, and starts afresh; so does a person's or the
// policy's word that the plan is given up, which starts nothing. The reason the undo had begun for stays the plan's.
func TestAnInterruptedUndoIsFinishedBeforeANewPlanStarts(t *testing.T) {
	ctx := context.Background()
	for _, again := range []bool{true, false} {
		r, db := runner(t)
		w := &world{fail: map[string]error{"start": errors.New("no room")}}
		crash := true
		plan := func() Plan {
			mark := w.step("mark", true)
			undo := mark.Undo
			mark.Undo = func(ctx context.Context) error {
				if crash {
					panic("the host dies")
				}
				return undo(ctx)
			}
			return Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("pin", true), mark, w.step("stop the runner", true), w.step("start", true)}}
		}
		func() {
			defer func() { _ = recover() }()
			_, _ = r.Continue(ctx, plan())
		}()
		old, _ := db.RunningPlan(ctx, "a")
		if old == nil || old.Done != 1 || ErrorText(old.Error) != "being undone: step 4 (start): no room" {
			t.Fatalf("%+v", old)
		}
		if left, _, err := r.Left(ctx, plan()); err != nil || left != LeftShort {
			t.Errorf("%v %v", left, err)
		}
		crash, w.did, w.fail = false, nil, nil
		if !again {
			if res, err := r.Abandon(ctx, plan(), "the home is back", false); err != nil || res.ID != old.ID || res.Status != state.PlanUndone || strings.Join(w.did, ",") != "undo mark,undo pin" {
				t.Errorf("%+v %v %v", res, err, w.did)
			}
		} else if res, err := r.Continue(ctx, plan()); err != nil || res.ID == old.ID || res.Status != state.PlanDone || strings.Join(w.did, ",") != "undo mark,undo pin,pin,mark,stop the runner,start" {
			t.Errorf("%+v %v %v", res, err, w.did)
		}
		if rec, _ := db.GetPlan(ctx, old.ID); rec.Status != state.PlanUndone || rec.Error != "step 4 (start): no room" {
			t.Errorf("%+v", rec)
		}
	}
}

// Nothing is run, undone or given up once Hermes stops, and that is said as a stop, not as a failure.
func TestNothingBeginsWhileHermesStops(t *testing.T) {
	r, db := runner(t)
	w := &world{}
	p := Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("pin", true), w.step("start", true)}}
	db.CreatePlan(context.Background(), state.Plan{ID: "p", Group: "a", Kind: "promote", Steps: p.Names(), Created: time.Unix(1, 0)})
	db.UpdatePlan(context.Background(), "p", 1, state.PlanFailed, "step 2 (start): no\nundoing step 1 (pin): no", time.Unix(2, 0))
	ctx, stop := context.WithCancel(context.Background())
	stop()
	named := p
	named.ID = "p"
	for what, do := range map[string]func() (Result, error){
		"continue": func() (Result, error) { return r.Continue(ctx, p) },
		"abandon":  func() (Result, error) { return r.Abandon(ctx, p, "why", false) },
		"withdraw": func() (Result, error) { return r.Withdraw(ctx, named, "why") },
		"run":      func() (Result, error) { return r.Run(ctx, p) },
	} {
		if _, err := do(); !errors.Is(err, ErrStopped) || len(w.did) != 0 {
			t.Errorf("%s: %v %v", what, err, w.did)
		}
	}
}

func TestWithdrawRefusesWhatHasEnded(t *testing.T) {
	ctx := context.Background()
	r, db := runner(t)
	w := &world{}
	p := Plan{ID: "u", Named: true, Group: "a", Kind: "update", Steps: []Step{w.step("stop", true), {Name: "wait", Commit: true, Do: func(context.Context) error { return nil }}}}
	if _, err := r.Withdraw(ctx, p, "why"); err == nil {
		t.Error("no such plan")
	}
	db.CreatePlan(ctx, state.Plan{ID: "u", Group: "a", Kind: "update", Steps: p.Names(), Created: time.Unix(1, 0)})
	for _, rec := range []state.Plan{{Done: 2, Status: state.PlanRunning}, {Done: 2, Status: state.PlanDone}, {Status: state.PlanUndone}} {
		db.UpdatePlan(ctx, "u", rec.Done, rec.Status, "", time.Unix(2, 0))
		if _, err := r.Withdraw(ctx, p, "why"); err == nil || len(w.did) != 0 {
			t.Errorf("%+v: %v %v", rec, err, w.did)
		}
	}
	db.UpdatePlan(ctx, "u", 0, state.PlanRunning, "", time.Unix(2, 0))
	if res, err := r.Withdraw(ctx, p, "another host serves"); err != nil || res.Status != state.PlanUndone || strings.Join(w.did, ",") != "undo stop" {
		t.Errorf("the step it was on may be half done: %+v %v %v", res, err, w.did)
	}
}

// Nothing of a plan is undone while another plan of its group runs: that one may be bringing the data the undo would replace.
func TestNothingIsUndoneBesideARunningPlan(t *testing.T) {
	ctx := context.Background()
	r, db := runner(t)
	w := &world{}
	p := Plan{ID: "u", Group: "a", Kind: "update", Steps: []Step{w.step("stop", true), w.step("start", true)}}
	db.CreatePlan(ctx, state.Plan{ID: "u", Group: "a", Kind: "update", Steps: p.Names(), Created: time.Unix(1, 0)})
	db.UpdatePlan(ctx, "u", 1, state.PlanFailed, "undoing step 1 (stop): no", time.Unix(2, 0))
	db.CreatePlan(ctx, state.Plan{ID: "r", Group: "a", Kind: "receive", Steps: []string{"install"}, Created: time.Unix(3, 0)})
	for what, do := range map[string]func() (Result, error){
		"withdraw": func() (Result, error) { return r.Withdraw(ctx, p, "why") },
		"abandon":  func() (Result, error) { return r.Abandon(ctx, p, "why", true) },
	} {
		if _, err := do(); !errors.Is(err, ErrBusy) || len(w.did) != 0 {
			t.Errorf("%s: %v %v", what, err, w.did)
		}
	}
	if rec, _ := db.GetPlan(ctx, "u"); rec.Status != state.PlanFailed {
		t.Errorf("%+v", rec)
	}
}
