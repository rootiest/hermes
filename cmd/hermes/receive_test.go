// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const receiveManifest = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m}
  hestia: {tailnet: 100.64.0.9, role: worker}
failover_groups:
  a: {home: atlas, backups: [heracles], receive: {}}
  b: {home: heracles, backups: [atlas], receive: {}}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
`

func testReceiver(t *testing.T, self string, gate chan struct{}) (*receiver, *[]string) {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(receiveManifest))
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var froms []string
	r := &receiver{ctx: context.Background(), m: m, self: self, home: "/home/r", db: db, runner: &executor.Runner{DB: db}, logf: t.Logf,
		build: func(rc failback.Receive, id string) (executor.Plan, error) {
			froms = append(froms, rc.Stager.From)
			return executor.Plan{ID: id, Named: true, Group: rc.Group, Kind: failback.KindReceive, Steps: []executor.Step{
				{Name: "wait", Do: func(context.Context) error { <-gate; return nil }}}}, nil
		}}
	return r, &froms
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func TestTheReceiverRunsTheBackupsRequest(t *testing.T) {
	gate := make(chan struct{})
	r, froms := testReceiver(t, "atlas", gate)
	st, err := r.Receive("a", "heracles", "a-failback-1")
	if err != nil || st.Plan != "a-receive-a-failback-1" || (st.Status != "starting" && st.Status != state.PlanRunning) {
		t.Fatalf("%+v %v", st, err)
	}
	if len(*froms) != 1 || (*froms)[0] != "http://100.64.0.2:8421" {
		t.Errorf("staged from the backup's API: %v", *froms)
	}
	waitFor(t, func() bool { st, _ := r.Status("a", "heracles", "a-failback-1"); return st.Status == state.PlanRunning })
	// asked again while it runs: the same plan, not a second one
	if _, err := r.Receive("a", "heracles", "a-failback-1"); err != nil || len(*froms) != 1 {
		t.Errorf("again: %v %v", err, *froms)
	}
	close(gate)
	waitFor(t, func() bool { st, _ := r.Status("a", "heracles", "a-failback-1"); return st.Status == state.PlanDone })
	st, _ = r.Status("a", "heracles", "a-failback-1")
	if st.Done != 1 || st.Steps != 1 {
		t.Errorf("%+v", st)
	}
	if st, _ := r.Status("a", "heracles", "never-asked"); st.Status != "unknown" {
		t.Errorf("%+v", st)
	}
}

func TestTheReceiverRefusesAllButTheGroupsBackup(t *testing.T) {
	r, froms := testReceiver(t, "atlas", make(chan struct{}))
	for _, c := range []struct{ group, caller, ref string }{
		{"a", "hestia", "x"}, // not a backup
		{"a", "atlas", "x"},  // the home itself
		{"b", "atlas", "x"},  // a group this host is not the home of
		{"nope", "heracles", "x"},
	} {
		if _, err := r.Receive(c.group, c.caller, c.ref); !errors.Is(err, api.ErrNotAllowed) {
			t.Errorf("%+v: %v", c, err)
		}
		if _, err := r.Status(c.group, c.caller, c.ref); !errors.Is(err, api.ErrNotAllowed) {
			t.Errorf("status %+v: %v", c, err)
		}
	}
	if _, err := r.Receive("a", "heracles", "../x"); err == nil || errors.Is(err, api.ErrNotAllowed) {
		t.Errorf("a bad ref: %v", err)
	}
	if len(*froms) != 0 {
		t.Error("nothing was built")
	}
}

func TestTheReceiversReadsAreSignedForTheBackup(t *testing.T) {
	r, _ := testReceiver(t, "atlas", make(chan struct{}))
	var st *replicate.Stager
	r.build = func(rc failback.Receive, id string) (executor.Plan, error) {
		st = rc.Stager
		return executor.Plan{}, nil
	}
	var target string
	r.sign = func(_ *http.Request, _ []byte, to string) error { target = to; return nil }
	if _, err := r.plan("a", "heracles", "x"); err != nil || st.Sign == nil || st.Host != "heracles" {
		t.Fatalf("%+v %v", st, err)
	}
	if st.Sign(nil, nil, st.Host); target != "heracles" {
		t.Errorf("signed for %q", target)
	}
}

func TestAReceiveThatCannotStartSaysWhy(t *testing.T) {
	r, _ := testReceiver(t, "atlas", make(chan struct{}))
	r.runner.KillSwitch = func() bool { return true }
	if _, err := r.Receive("a", "heracles", "x1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { st, _ := r.Status("a", "heracles", "x1"); return st.Status == "refused" })
	if st, _ := r.Status("a", "heracles", "x1"); !strings.Contains(st.Error, "kill switch") {
		t.Errorf("%+v", st)
	}
	// once the switch is off, asking again starts it
	r.runner.KillSwitch = nil
	r.build = func(rc failback.Receive, id string) (executor.Plan, error) {
		return executor.Plan{ID: id, Named: true, Group: rc.Group, Kind: failback.KindReceive, Steps: []executor.Step{{Name: "s", Do: func(context.Context) error { return nil }}}}, nil
	}
	if _, err := r.Receive("a", "heracles", "x1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { st, _ := r.Status("a", "heracles", "x1"); return st.Status == state.PlanDone })
}

type recCompose struct{ calls *[]string }

func (c recCompose) Up(_ context.Context, dir string, svcs ...string) error {
	*c.calls = append(*c.calls, "up "+filepath.Base(dir))
	return nil
}

func (c recCompose) Stop(_ context.Context, dir string, svcs ...string) error {
	*c.calls = append(*c.calls, "stop "+filepath.Base(dir))
	return nil
}

func TestTheReceiverStopsAndStartsTheHomesServicesForADrill(t *testing.T) {
	r, _ := testReceiver(t, "atlas", make(chan struct{}))
	var calls []string
	r.steps = &executor.Steps{Home: "/home/r", Compose: recCompose{&calls}}
	st, err := r.Quiesce("a", "heracles", "drill-q-1", false)
	if err != nil || st.Plan != "a-quiesce-drill-q-1" {
		t.Fatalf("%+v %v", st, err)
	}
	waitFor(t, func() bool {
		st, _ := r.QuiesceStatus("a", "heracles", "drill-q-1", false)
		return st.Status == state.PlanDone
	})
	if len(calls) != 1 || calls[0] != "stop gitea" {
		t.Errorf("the home's services are stopped, nothing else: %v", calls)
	}
	// the stop and the start are different plans of the same ref
	if st, _ := r.QuiesceStatus("a", "heracles", "drill-q-1", true); st.Status != "unknown" {
		t.Errorf("not started yet: %+v", st)
	}
	if st, err = r.Quiesce("a", "heracles", "drill-q-1", true); err != nil || st.Plan != "a-unquiesce-drill-q-1" {
		t.Fatalf("%+v %v", st, err)
	}
	waitFor(t, func() bool {
		st, _ := r.QuiesceStatus("a", "heracles", "drill-q-1", true)
		return st.Status == state.PlanDone
	})
	if len(calls) != 2 || calls[1] != "up gitea" {
		t.Errorf("and started again: %v", calls)
	}
	// only the group's backups, as a receive
	for _, c := range []struct{ group, caller string }{{"a", "hestia"}, {"a", "atlas"}, {"b", "atlas"}, {"nope", "heracles"}} {
		if _, err := r.Quiesce(c.group, c.caller, "x", false); !errors.Is(err, api.ErrNotAllowed) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// A receive that succeeds leaves the group with its own archive only; one that fails, or leaves a service not started, removes nothing, and the archive
// of a receive that needs a person is kept (hermes #377).
func TestAReceiveRemovesTheArchivesOfEarlierOnes(t *testing.T) {
	const (
		oldest = "a-receive-a-failback-20261025T235040-08db4b"
		failed = "a-receive-a-failback-20261026T022255-525ac5"
		older  = "a-receive-a-failback-20261026T130456-3b886d"
		ref    = "a-failback-20261225T010203-aabbcc"
	)
	boom := errors.New("boom")
	for _, c := range []struct {
		name  string
		steps []executor.Step
		want  string // the plan's end
		left  []string
	}{
		{"done", []executor.Step{{Name: "ok", Do: func(context.Context) error { return nil }}}, state.PlanDone, []string{failed, "a-receive-" + ref}},
		{"undone", []executor.Step{{Name: "no", Do: func(context.Context) error { return boom }}}, state.PlanUndone,
			[]string{oldest, failed, older, "a-receive-" + ref}},
		{"degraded", []executor.Step{{Name: "ok", Do: func(context.Context) error { return nil }, Commit: true},
			{Name: "no", Optional: true, Do: func(context.Context) error { return boom }}}, state.PlanDone,
			[]string{oldest, failed, older, "a-receive-" + ref}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, _ := testReceiver(t, "atlas", nil)
			r.home = t.TempDir()
			dir := filepath.Join(r.home, ".hermes-failback", "a")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{oldest, failed, older, "a-receive-" + ref} {
				if err := os.WriteFile(failback.Archive(r.home, "a", id), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// one of the earlier receives failed and needs a person
			if err := r.db.CreatePlan(r.ctx, state.Plan{ID: failed, Group: "a", Kind: failback.KindReceive, Steps: []string{"x"}, Status: state.PlanRunning}); err != nil {
				t.Fatal(err)
			}
			if err := r.db.UpdatePlan(r.ctx, failed, 0, state.PlanFailed, "boom", time.Now()); err != nil {
				t.Fatal(err)
			}
			r.build = func(rc failback.Receive, id string) (executor.Plan, error) {
				return executor.Plan{ID: id, Named: true, Group: rc.Group, Kind: failback.KindReceive, Steps: c.steps}, nil
			}
			if _, err := r.Receive("a", "heracles", ref); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { r.mu.Lock(); defer r.mu.Unlock(); return !r.active["a-receive-"+ref] })
			if st, _ := r.Status("a", "heracles", ref); st.Status != c.want {
				t.Errorf("ended %+v, want %s", st, c.want)
			}
			es, _ := os.ReadDir(dir)
			var got, want []string
			for _, e := range es {
				got = append(got, e.Name())
			}
			for _, id := range c.left {
				want = append(want, "before-"+id+".tgz")
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("left %v, want %v", got, want)
			}
		})
	}
}

// directAsker is the real step's Asker over the real receiver, without HTTP: what it was asked, and a hook before each status.
type directAsker struct {
	r           func() *receiver
	posts, gets int
	beforeGet   func(n int)
}

func (a *directAsker) Receive(_ context.Context, _, group, ref string) (api.ReceiveStatus, error) {
	a.posts++
	return a.r().Receive(group, "heracles", ref)
}

func (a *directAsker) Status(_ context.Context, _, group, ref string) (api.ReceiveStatus, error) {
	a.gets++
	if a.beforeGet != nil {
		a.beforeGet(a.gets)
	}
	return a.r().Status(group, "heracles", ref)
}

// The home's Hermes restarts during its receive: the record still says running and nothing runs it. The backup's next look is told so and asks
// again, which resumes the plan from the step it was on.
func TestAReceiveTheHomesRestartInterruptedIsResumed(t *testing.T) {
	for _, finished := range []bool{false, true} { // the restart in the middle of the step, or just after the plan ended
		gate := make(chan struct{})
		installing := make(chan struct{}, 2) // the install step has begun, once per run of it
		first, _ := testReceiver(t, "atlas", gate)
		stop, stopped := context.WithCancel(context.Background())
		first.ctx = stop
		var ran []string
		first.build = func(rc failback.Receive, id string) (executor.Plan, error) {
			return executor.Plan{ID: id, Named: true, Group: rc.Group, Kind: failback.KindReceive, Steps: []executor.Step{
				{Name: "stage", Do: func(context.Context) error { ran = append(ran, "stage"); return nil }},
				{Name: "install", Do: func(ctx context.Context) error {
					ran = append(ran, "install")
					installing <- struct{}{}
					select {
					case <-gate:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}}}}, nil
		}
		cur := first
		a := &directAsker{r: func() *receiver { return cur }}
		a.beforeGet = func(n int) {
			if n != 2 {
				return
			}
			waitFor(t, func() bool { return len(installing) > 0 }) // "stage" is recorded as done a moment before the install begins
			if finished {
				close(gate)
			}
			waitFor(t, func() bool { // the old process: killed in the step, or ended
				rec, _ := first.db.GetPlan(context.Background(), "a-receive-a-failback-1")
				return rec != nil && rec.Done == map[bool]int{false: 1, true: 2}[finished]
			})
			stopped()
			waitFor(t, func() bool { first.mu.Lock(); defer first.mu.Unlock(); return len(first.active) == 0 })
			cur = &receiver{ctx: context.Background(), m: first.m, self: first.self, home: first.home, db: first.db, runner: first.runner, logf: t.Logf, build: first.build}
			if !finished {
				close(gate)
			}
		}
		step := failback.AskReceive(a, "atlas", "a", time.Hour, 10*time.Second, func(context.Context, time.Duration) error { time.Sleep(5 * time.Millisecond); return nil })
		db, err := state.Open(filepath.Join(t.TempDir(), "backup.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		res, err := (&executor.Runner{DB: db}).Run(context.Background(), executor.Plan{ID: "a-failback-1", Named: true, Group: "a", Kind: failback.KindFailback, Steps: []executor.Step{step}})
		if err != nil || res.Status != state.PlanDone {
			t.Fatalf("finished %v: %+v %v (%d posts, %d gets)", finished, res, err, a.posts, a.gets)
		}
		want := map[bool]string{false: "stage,install,install", true: "stage,install"}[finished]
		if got := strings.Join(ran, ","); got != want || a.posts != map[bool]int{false: 2, true: 1}[finished] {
			t.Errorf("finished %v: ran %s with %d posts, want %s", finished, got, a.posts, want)
		}
	}
}

// A home whose Hermes is from before "interrupted" says "running" of a receive its restart cut short: the backup waits out its time, undoes nothing,
// and its next try sends the request again, which carries the receive on.
func TestAReceiveInterruptedOnAnOlderHomeIsCarriedOnByTheNextTry(t *testing.T) {
	r, _ := testReceiver(t, "atlas", nil)
	ran := 0
	r.build = func(rc failback.Receive, id string) (executor.Plan, error) {
		return executor.Plan{ID: id, Named: true, Group: rc.Group, Kind: failback.KindReceive, Steps: []executor.Step{
			{Name: "install", Do: func(context.Context) error { ran++; return nil }}}}, nil
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "backup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	home := &olderHome{directAsker: directAsker{r: func() *receiver { return r }}, lost: true}
	undone := false
	plan := func() executor.Plan {
		ask := failback.AskReceive(home, "atlas", "a", time.Minute, 10*time.Second, func(context.Context, time.Duration) error {
			if !home.lost { // the receive runs in the background
				waitFor(t, func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.active) == 0 })
			}
			return nil
		})
		ask.Commit = true
		return executor.Plan{Group: "a", Kind: failback.KindFailback, Steps: []executor.Step{
			{Name: "stop", Do: func(context.Context) error { return nil }, Undo: func(context.Context) error { undone = true; return nil }}, ask}}
	}
	back := &executor.Runner{DB: db}
	res, err := back.Continue(context.Background(), plan())
	if err != nil || !errors.Is(res.Err, executor.ErrPastNoReturn) || undone || ran != 0 || home.posts != 1 {
		t.Fatalf("it may be serving: %+v %v, undone %v, ran %d, %d posts", res, err, undone, ran, home.posts)
	}
	home.lost = false
	res2, err := back.Continue(context.Background(), plan())
	if err != nil || res2.ID != res.ID || res2.Status != state.PlanDone || ran != 1 || home.posts != 2 {
		t.Errorf("the next try: %+v %v, ran %d, %d posts", res2, err, ran, home.posts)
	}
}

// olderHome records the first request as running and runs nothing (lost: its Hermes restarted at once), and never says "interrupted".
type olderHome struct {
	directAsker
	lost bool
}

func (h *olderHome) Receive(ctx context.Context, host, group, ref string) (api.ReceiveStatus, error) {
	if !h.lost {
		return h.directAsker.Receive(ctx, host, group, ref)
	}
	h.posts++
	id, _ := failback.ReceiveID(group, ref)
	err := h.r().db.CreatePlan(ctx, state.Plan{ID: id, Group: group, Kind: failback.KindReceive, Steps: []string{"install"}, Created: time.Now()})
	return api.ReceiveStatus{Plan: id, Status: state.PlanRunning}, err
}

func (h *olderHome) Status(ctx context.Context, host, group, ref string) (api.ReceiveStatus, error) {
	st, err := h.directAsker.Status(ctx, host, group, ref)
	if st.Status == api.ReceiveInterrupted {
		st.Status = state.PlanRunning
	}
	return st, err
}

// What a crash of Hermes left at work in a helper container is waited for: the receive is not carried on beside it. A new request does not wait.
func TestAReceiveIsNotCarriedOnBesideWhatItLeftRunning(t *testing.T) {
	ctx := context.Background()
	gate := make(chan struct{})
	close(gate)
	r, _ := testReceiver(t, "atlas", gate)
	started := time.Now()
	docker := fakeContainers{cts: []dockeract.Container{
		{Name: "job-hermes-1", State: "exited", Created: started.Add(-time.Hour)},
		{Name: "job-hermes-2", State: "running", Created: started.Add(time.Minute)},
		{Name: "gitea", State: "running", Created: started.Add(-time.Hour)}}}
	if err := earlierHelper(docker, started)(ctx); err != nil {
		t.Errorf("none is left: %v", err)
	}
	docker.cts = append(docker.cts, dockeract.Container{Name: "job-hermes-3", State: "running", Created: started.Add(-time.Minute)})
	r.earlier = earlierHelper(docker, started)
	r.Receive("a", "heracles", "f-1")
	waitFor(t, func() bool { st, _ := r.Status("a", "heracles", "f-1"); return st.Status == state.PlanDone })
	r.db.CreatePlan(ctx, state.Plan{ID: "a-receive-f-2", Group: "a", Kind: failback.KindReceive, Steps: []string{"wait"}, Created: time.Now()})
	r.Receive("a", "heracles", "f-2")
	r.plans.Wait()
	if st, _ := r.Status("a", "heracles", "f-2"); st.Status != api.ReceiveInterrupted || !strings.Contains(st.Error, "job-hermes-3") {
		t.Errorf("%+v", st)
	}
	docker.cts = docker.cts[:3]
	r.earlier = earlierHelper(docker, started)
	r.Receive("a", "heracles", "f-2")
	waitFor(t, func() bool { st, _ := r.Status("a", "heracles", "f-2"); return st.Status == state.PlanDone })
}

// A stopping Hermes ends the step its receive is on, and waits for that and for an undo that has begun.
func TestTheReceiverEndsWhatItRunsWhenHermesStops(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := manifest.Parse(strings.NewReader(receiveManifest))
	if err != nil {
		t.Fatal(err)
	}
	for _, undoing := range []bool{false, true} {
		r, end := startReceiver(context.Background(), m, "atlas", home)
		began, undone := make(chan struct{}), false
		r.build = func(rc failback.Receive, id string) (executor.Plan, error) {
			return executor.Plan{ID: id, Named: true, Group: rc.Group, Kind: failback.KindReceive, Steps: []executor.Step{
				{Name: "stop", Do: func(context.Context) error { return nil }, Undo: func(context.Context) error {
					close(began)
					time.Sleep(50 * time.Millisecond)
					undone = true
					return nil
				}},
				{Name: "stage", Do: func(ctx context.Context) error {
					if undoing {
						return errors.New("no answer")
					}
					close(began)
					<-ctx.Done()
					return ctx.Err()
				}}}}, nil
		}
		ref := map[bool]string{false: "f-1", true: "f-2"}[undoing]
		if _, err := r.Receive("a", "heracles", ref); err != nil {
			t.Fatal(err)
		}
		<-began
		end()
		db, err := state.Open(defaultStatePath())
		if err != nil {
			t.Fatal(err)
		}
		rec, _ := db.GetPlan(context.Background(), "a-receive-"+ref)
		want := map[bool]string{false: state.PlanRunning, true: state.PlanUndone}[undoing]
		if undone != undoing || rec == nil || rec.Status != want {
			t.Errorf("undoing %v: undone %v, %+v", undoing, undone, rec)
		}
		if rec.Status == state.PlanRunning { // the next one may begin
			_ = db.UpdatePlan(context.Background(), rec.ID, 0, state.PlanUndone, "", time.Now())
		}
		db.Close()
	}
}
