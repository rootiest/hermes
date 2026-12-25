// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// project is a compose project of an app and its database for a plan whose stop or start fails: what runs, on which image, and what was done.
type project struct {
	t       *testing.T
	log     []string
	tag     string            // the image ID the app's tag names
	running map[string]string // compose service -> image ID
	healthy bool              // whether the new version becomes healthy
	up      func() error      // asked by each up once the database runs, before the app starts (nil: it starts)
	stop    func() error      // asked by each stop once the app stopped, before the database does (nil: it stops)
}

func (p *project) Up(context.Context, string, ...string) error {
	p.log = append(p.log, "up "+p.tag)
	p.running["db"] = "sha256:db"
	if p.up != nil {
		if err := p.up(); err != nil {
			return err
		}
	}
	p.running["app"] = p.tag
	return nil
}

func (p *project) Stop(context.Context, string, ...string) error {
	p.log = append(p.log, "stop")
	delete(p.running, "app")
	if p.stop != nil {
		if err := p.stop(); err != nil {
			return err
		}
	}
	delete(p.running, "db")
	return nil
}

// Run is the helper container: it must never touch the data while a container of the project runs on it.
func (p *project) Run(ctx context.Context, mounts []executor.Mount, script string) error {
	if len(p.running) > 0 {
		p.t.Errorf("the data is touched while %v runs, after %v", p.running, p.log)
	}
	return fakeRoot{&p.log}.Run(ctx, mounts, script)
}

func (p *project) runs() string {
	var out []string
	for s, im := range p.running {
		out = append(out, s+"="+im)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

const (
	oldRuns = "app=sha256:old,db=sha256:db"
	newRuns = "app=sha256:new,db=sha256:db"
)

var appItem = HomeItem{Service: "notes", Compose: "app", Dir: "docker/notes", Ref: "example/notes:3", Container: "app", OldID: "sha256:old",
	From: "example/notes@sha256:new", Health: "docker", Paths: []string{"docker/notes/postgres"}, With: []string{"db"}, Action: HomeUpdate}

func newProject(t *testing.T) (*project, Updater, *executor.Runner, string) {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	p := &project{t: t, tag: "sha256:old", running: map[string]string{"app": "sha256:old", "db": "sha256:db"}, healthy: true}
	home, pages := t.TempDir(), t.TempDir()
	u := Updater{HomeDir: home, Pages: pages, HealthTries: 2,
		Steps: &executor.Steps{Home: home, Compose: p, Root: p, Sleep: func(context.Context, time.Duration) error { return nil },
			Health: func(context.Context, string) (string, error) {
				if p.running["app"] == "sha256:old" || (p.running["app"] == "sha256:new" && p.healthy) {
					return "healthy", nil
				}
				return "unhealthy", nil
			}},
		Pull: func(context.Context, string) error { return nil },
		Tag: func(_ context.Context, image, ref string) error {
			if ref == "example/notes:3" {
				p.tag = "sha256:" + image[strings.LastIndex(image, ":")+1:]
			}
			return nil
		}}
	return p, u, &executor.Runner{DB: db}, filepath.Join(pages, "notes")
}

// once is an up or stop that fails the first time only.
func once(err error) func() error {
	return func() error { e := err; err = nil; return e }
}

func isUp(page string) bool { _, err := os.Stat(page); return err == nil }

var errStart, errStop = errors.New("the app did not start"), errors.New("the database did not stop")

// A start that fails halfway leaves the database running on the data the new version may have touched: the project is stopped before the data
// from before is put back, and the old version starts on it.
func TestAFailedStartStopsTheProjectBeforeTheRestore(t *testing.T) {
	p, u, r, page := newProject(t)
	p.up = once(errStart)
	res, err := r.Run(context.Background(), u.PlanFor("update-notes-1", appItem))
	if err != nil || res.Status != state.PlanUndone || !errors.Is(res.Err, errStart) {
		t.Fatalf("%v %+v", err, res)
	}
	if got, want := strings.Join(p.log, ","), "stop,backup,up sha256:new,stop,restore,up sha256:old"; got != want {
		t.Errorf("the steps:\n got %s\nwant %s", got, want)
	}
	if p.runs() != oldRuns || isUp(page) {
		t.Errorf("the old version serves again: %s, page up: %v", p.runs(), isUp(page))
	}
}

// When the project cannot be stopped, the data stays as it is and a person is asked: nothing is restored under a running database.
func TestAProjectThatCannotBeStoppedIsNotRestored(t *testing.T) {
	p, u, r, page := newProject(t)
	p.up = func() error { p.stop = func() error { return errStop }; return errStart }
	res, err := r.Run(context.Background(), u.PlanFor("update-notes-1", appItem))
	if err != nil || res.Status != state.PlanFailed || !errors.Is(res.Err, errStart) || !errors.Is(res.Err, errStop) {
		t.Fatalf("%v %+v", err, res)
	}
	if got, want := strings.Join(p.log, ","), "stop,backup,up sha256:new,stop"; got != want {
		t.Errorf("the steps:\n got %s\nwant %s", got, want)
	}
	if !isUp(page) {
		t.Error("the maintenance page stays up while the service is down")
	}
}

// An update that archives nothing goes back to the old version after a failed start.
func TestAFailedStartWithoutDataStartsTheOldVersion(t *testing.T) {
	p, u, r, _ := newProject(t)
	p.up = once(errStart)
	it := appItem
	it.Paths = nil
	res, err := r.Run(context.Background(), u.PlanFor("update-notes-1", it))
	if err != nil || res.Status != state.PlanUndone || p.runs() != oldRuns || slices.Contains(p.log, "restore") {
		t.Errorf("%v %+v: %s after %v", err, res, p.runs(), p.log)
	}
}

// A stop that fails halfway is put back: what it stopped is started again, on the old version and the data nothing touched.
func TestAFailedStopStartsTheProjectAgain(t *testing.T) {
	p, u, r, page := newProject(t)
	p.stop = once(errStop)
	res, err := r.Run(context.Background(), u.PlanFor("update-notes-1", appItem))
	if err != nil || res.Status != state.PlanUndone || !errors.Is(res.Err, errStop) {
		t.Fatalf("%v %+v", err, res)
	}
	if got, want := strings.Join(p.log, ","), "stop,up sha256:old"; got != want {
		t.Errorf("the steps:\n got %s\nwant %s", got, want)
	}
	if p.runs() != oldRuns || isUp(page) {
		t.Errorf("the old version serves again: %s, page up: %v", p.runs(), isUp(page))
	}
}

func TestAFailedStopThatCannotBePutBackNeedsAPerson(t *testing.T) {
	p, u, r, page := newProject(t)
	p.stop, p.up = once(errStop), once(errStart)
	res, err := r.Run(context.Background(), u.PlanFor("update-notes-1", appItem))
	if err != nil || res.Status != state.PlanFailed || !errors.Is(res.Err, errStop) || !errors.Is(res.Err, errStart) || !isUp(page) {
		t.Errorf("%v %+v, page up: %v", err, res, isUp(page))
	}
}

// An update cut off while it started the new version is carried on at that step; when the start then fails, the project is stopped before the
// restore as in an update that was not cut off.
func TestAnUpdateCarriedOnAtItsStartRollsBackTheSameWay(t *testing.T) {
	p, u, r, _ := newProject(t)
	plan := u.PlanFor("update-notes-1", appItem)
	at := slices.IndexFunc(plan.Names(), func(n string) bool { return strings.HasPrefix(n, "start ") })
	ctx := context.Background()
	for _, s := range plan.Steps[:at] {
		if err := s.Do(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.DB.CreatePlan(ctx, state.Plan{ID: plan.ID, Group: plan.Group, Kind: plan.Kind, Steps: plan.Names(), Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := r.DB.UpdatePlan(ctx, plan.ID, at, state.PlanRunning, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	p.running["db"] = "sha256:db" // the start had come this far
	p.up = once(errStart)
	res, err := r.Run(ctx, plan)
	if err != nil || res.Status != state.PlanUndone || p.runs() != oldRuns {
		t.Errorf("%v %+v: %s after %v", err, res, p.runs(), p.log)
	}
}

// Taking back a copy of a pair whose stop fails leaves the copy as it was, running the new version; a start that fails after the restore needs a
// person and restores nothing again.
func TestAFailedStopOrStartWhileTakingACopyBack(t *testing.T) {
	setup := func(t *testing.T) (*project, Updater, *executor.Runner, string) {
		p, u, r, page := newProject(t)
		p.tag, p.running["app"] = "sha256:new", "sha256:new"
		archive := u.Archive("update-notes-1")
		if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(archive, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p, u, r, page
	}
	p, u, r, page := setup(t)
	p.stop = once(errStop)
	res, err := r.Run(context.Background(), u.RollbackPlanFor("rollback-notes-1", "update-notes-1", []HomeItem{appItem}))
	if err != nil || res.Status != state.PlanUndone || p.runs() != newRuns || isUp(page) {
		t.Errorf("the stop: %v %+v: %s after %v", err, res, p.runs(), p.log)
	}
	p, u, r, page = setup(t)
	p.up = once(errStart)
	res, err = r.Run(context.Background(), u.RollbackPlanFor("rollback-notes-1", "update-notes-1", []HomeItem{appItem}))
	if got := strings.Join(p.log, ","); err != nil || res.Status != state.PlanFailed || got != "stop,restore,up sha256:old" || !isUp(page) {
		t.Errorf("the start: %v %+v after %s", err, res, got)
	}
}

// A host that rebooted in the middle of an update has the project running again when the update is carried on. Wherever it was cut off, it is
// stopped before its data is archived (project.Run fails the test otherwise), and ends running the new version, judged healthy as it runs then;
// when that one is not healthy, the old version is back on its data.
func TestAnUpdateCarriedOnAfterARebootStopsTheProjectFirst(t *testing.T) {
	ctx := context.Background()
	names := func() []string { _, u, _, _ := newProject(t); return u.PlanFor("update-notes-1", appItem).Names() }()
	for at := range names {
		for _, healthy := range []bool{true, false} {
			p, u, r, page := newProject(t)
			p.healthy = healthy
			plan := u.PlanFor("update-notes-1", appItem)
			for _, s := range plan.Steps[:at] {
				if err := s.Do(ctx); err != nil && !strings.HasPrefix(s.Name, "wait ") {
					t.Fatal(err)
				}
			}
			if err := r.DB.CreatePlan(ctx, state.Plan{ID: plan.ID, Group: plan.Group, Kind: plan.Kind, Steps: plan.Names(), Created: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := r.DB.UpdatePlan(ctx, plan.ID, at, state.PlanRunning, "", time.Now()); err != nil {
				t.Fatal(err)
			}
			if p.running["app"] == "" {
				p.running = map[string]string{"app": "sha256:old", "db": "sha256:db"} // Docker started the containers it had
			}
			res, err := r.Run(ctx, plan)
			want, runs := state.PlanDone, newRuns
			if !healthy {
				want, runs = state.PlanUndone, oldRuns
			}
			if err != nil || res.Status != want || p.runs() != runs || isUp(page) {
				t.Errorf("cut off at %q, healthy %v: %v %+v: %s after %v, page up %v", names[at], healthy, err, res, p.runs(), p.log, isUp(page))
			}
		}
	}
}

// An update cut off between two health waits judges every container again: the one found healthy before was started again since.
func TestAnUpdateCarriedOnJudgesEveryContainerAgain(t *testing.T) {
	ctx := context.Background()
	p, u, r, _ := newProject(t)
	it := appItem
	it.Wait = []string{"db"}
	health := u.Steps.Health
	u.Steps.Health = func(ctx context.Context, c string) (string, error) {
		if c == "db" {
			return "healthy", nil
		}
		return health(ctx, c)
	}
	plan := u.PlanFor("update-notes-1", it)
	last := len(plan.Steps) - 1
	for _, s := range plan.Steps[:last] {
		if err := s.Do(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.DB.CreatePlan(ctx, state.Plan{ID: plan.ID, Group: plan.Group, Kind: plan.Kind, Steps: plan.Names(), Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := r.DB.UpdatePlan(ctx, plan.ID, last, state.PlanRunning, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	p.healthy = false // the new version does not get healthy a second time
	if res, err := r.Run(ctx, plan); err != nil || res.Status != state.PlanUndone || p.runs() != oldRuns || !NewVersionFailed(res.Step) {
		t.Errorf("%v %+v: %s after %v", err, res, p.runs(), p.log)
	}
}
