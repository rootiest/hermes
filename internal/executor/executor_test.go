// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package executor

import (
	"context"
	"errors"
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
		w.step("pin the racknerd pool", true), w.step("set the promoted marker", true), w.step("stop the CI runner", true),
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
	if strings.Join(w.did, ",") != "pin the racknerd pool,set the promoted marker,stop the CI runner,start pocket-id,start gitea" {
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
	want := "pin the racknerd pool,set the promoted marker,stop the CI runner,start pocket-id," +
		"undo start pocket-id,undo stop the CI runner,undo set the promoted marker,undo pin the racknerd pool"
	if strings.Join(w.did, ",") != want {
		t.Errorf("undone newest first, the failed step not undone:\n got %v\nwant %s", w.did, want)
	}
	if p, _ := db.GetPlan(context.Background(), res.ID); p.Status != state.PlanUndone || p.Done != 0 || !strings.Contains(p.Error, "compose up failed") {
		t.Errorf("record: %+v", p)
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
	if p, _ := db.GetPlan(context.Background(), res.ID); p.Status != state.PlanFailed || p.Done != 4 {
		t.Errorf("record keeps where it stopped: %+v", p)
	}
}

func TestPastThePointOfNoReturnNothingIsUndone(t *testing.T) {
	r, _ := runner(t)
	w := &world{fail: map[string]error{"unpin the racknerd pool": errors.New("cloudflare 500")}}
	fb := Plan{Group: "a", Kind: "failback", Steps: []Step{
		w.step("stop the services here", true), w.step("move the data home", false), w.step("start them at home", true),
		{Name: "check the home answers", Do: func(context.Context) error { w.did = append(w.did, "check"); return nil }, Commit: true},
		w.step("unpin the racknerd pool", true), w.step("clear the marker", true),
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
	want := "start pocket-id,undo start pocket-id,undo stop the CI runner,undo set the promoted marker,undo pin the racknerd pool"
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

func TestContinueWaitsForAPersonAfterAFailedUndo(t *testing.T) {
	ctx := context.Background()
	r, _ := runner(t)
	w := &world{fail: map[string]error{"start": errors.New("no room"), "undo pin": errors.New("Cloudflare down")}}
	plan := func() Plan {
		return Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("pin", true), w.step("start", true)}}
	}
	if res, err := r.Continue(ctx, plan()); err != nil || res.Status != state.PlanFailed {
		t.Fatalf("an undo failed: %+v %v", res, err)
	}
	if _, err := r.Continue(ctx, plan()); !errors.Is(err, ErrNeedsPerson) {
		t.Errorf("no new promotion until a person looks: %v", err)
	}
	// another kind is not held back by it
	fb := Plan{Group: "a", Kind: "failback", Steps: []Step{w.step("stop", false)}}
	if res, err := r.Continue(ctx, fb); err != nil || res.Status != state.PlanDone {
		t.Errorf("a failback: %+v %v", res, err)
	}
	// nor a plan with other steps than the failed one
	other := Plan{Group: "a", Kind: "promote", Steps: []Step{w.step("pin", true)}}
	if _, err := r.Continue(ctx, other); !errors.Is(err, ErrNeedsPerson) {
		t.Errorf("other steps: %v", err)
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
