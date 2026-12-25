// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// interrupt leaves an update of the service as a crash does right before its step that begins with at: its pending file, and its plan running.
func interrupt(t *testing.T, l *localUpdate, service, at string) pendingUpdate {
	t.Helper()
	ctx := context.Background()
	plan, err := l.planner([]string{service}).Plan(ctx, []string{service})
	if err != nil {
		t.Fatal(err)
	}
	p := pendingOf("update-"+service+"-20261224T033000", update.Batches(plan.Items)[0])
	steps := l.updater.PlanForAll(p.ID, p.all()).Steps
	names := l.updater.PlanForAll(p.ID, p.all()).Names()
	n := slices.IndexFunc(names, func(s string) bool { return strings.HasPrefix(s, at) })
	for _, s := range steps[:n] {
		if err := s.Do(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.db.CreatePlan(ctx, state.Plan{ID: p.ID, Group: "service:" + service, Kind: "update", Steps: names, Created: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := l.db.UpdatePlan(ctx, p.ID, n, state.PlanRunning, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	if err := os.WriteFile(localPendingPath(service), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// stopped is the local update's planner while the service's containers are down: its dry run has nothing to update.
func stopped(l *localUpdate) {
	planner := l.planner
	l.planner = func(ids []string) *update.HomePlanner {
		h := planner(ids)
		h.Running = func(_ context.Context, _, compose string) (update.Running, error) {
			return update.Running{Container: compose, ImageID: "sha256:old", State: "exited"}, nil
		}
		return h
	}
}

// An update cut off after it stopped its service is an item of the scheduled task's plan although nothing else has an update, so the run applies
// and carries it on; until then a dry run and /problems name it.
func TestTheUpdateTaskCarriesOnAnInterruptedUpdate(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	ctx := context.Background()
	p := interrupt(t, l, "joplin", "back up ")
	stopped(l)
	c.log = nil
	problems := updateProblems(l.m, "atlas", l.db)
	if got := problems(ctx); len(got) != 1 || !strings.Contains(got[0], "the update of joplin/joplin-app was cut off at step 4 of 8 (back up docker/joplin/data/postgres)") {
		t.Errorf("problems: %q", got)
	}
	var out, errb bytes.Buffer
	if code := l.run(ctx, "all", false, false, &out, &errb); code != 0 || !strings.Contains(out.String(), "interrupted: the update of joplin/joplin-app (plan "+p.ID+")") || len(c.log) != 0 {
		t.Errorf("a dry run says it and changes nothing: %d %v\n%s", code, c.log, out.String())
	}
	task := &updateTask{db: l.db, self: "atlas", now: time.Now, logf: t.Logf,
		run: func(ctx context.Context, apply bool, stdout, stderr io.Writer) int {
			return l.run(ctx, "all", apply, false, stdout, stderr)
		},
		send: func(context.Context, string, string, string) error { return nil }}
	s, _ := schedule.Parse("daily 03:30")
	r := &tasks.Runner{State: l.db, Entries: []tasks.Entry{{Task: task, Cfg: tasks.Config{Mode: manifest.ModeOn, Schedule: s, Timeout: time.Minute, MaxObjects: 200, MaxBytes: 1}}}}
	run, err := r.Run(ctx, "update", tasks.RunOptions{})
	if err != nil || run.Status != state.StatusOK || len(run.Items) != 1 || run.Items[0].ID != "joplin/joplin-app" || run.Items[0].Outcome != state.ItemDone ||
		!strings.HasPrefix(run.Items[0].Reason, "carries on the interrupted update: ") {
		t.Fatalf("%+v %v", run, err)
	}
	if got := strings.Join(c.log, ","); got != "stop joplin joplin-app,joplin-db,backup,up joplin joplin-app,joplin-db" {
		t.Errorf("stopped again before it is archived: %s", got)
	}
	if rec, _ := l.db.GetPlan(ctx, p.ID); rec.Status != state.PlanDone {
		t.Errorf("%+v", rec)
	}
	if got := problems(ctx); len(got) != 0 {
		t.Errorf("nothing is left: %q", got)
	}
}

// One update that cannot be carried on to the new version does not keep the next one from it.
func TestEveryInterruptedUpdateIsCarriedOn(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	ctx := context.Background()
	a, b := interrupt(t, l, "joplin", "start "), interrupt(t, l, "wakapi", "start ")
	c.during = func(what string) error {
		if what == "up" {
			c.during = nil
			return errors.New("exit status 1")
		}
		return nil
	}
	var out, errb bytes.Buffer
	if code := l.run(ctx, "joplin", true, false, &out, &errb); code != 1 {
		t.Errorf("exit %d", code)
	}
	if plans, _ := l.db.Plans(ctx, "service:joplin", 5); len(plans) != 1 {
		t.Errorf("a version just rolled back is not tried again at once: %+v", plans)
	}
	for id, want := range map[string]string{a.ID: state.PlanUndone, b.ID: state.PlanDone} {
		if rec, _ := l.db.GetPlan(ctx, id); rec.Status != want {
			t.Errorf("%s: %+v\n%s", id, rec, errb.String())
		}
	}
}

// Nor does one that ends failed and needs a person, although the run then stops before it plans anything new.
func TestAFailedResumeDoesNotKeepTheNextFromBeingCarriedOn(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	ctx := context.Background()
	a, b := interrupt(t, l, "joplin", "start "), interrupt(t, l, "wakapi", "start ")
	ups := 0
	c.during = func(what string) error {
		if what == "up" {
			if ups++; ups <= 2 { // the new version, then the one from before
				return errors.New("no space left")
			}
		}
		return nil
	}
	var out, errb bytes.Buffer
	if code := l.run(ctx, "all", true, false, &out, &errb); code != 1 {
		t.Errorf("exit %d", code)
	}
	for id, want := range map[string]string{a.ID: state.PlanFailed, b.ID: state.PlanDone} {
		if rec, _ := l.db.GetPlan(ctx, id); rec.Status != want {
			t.Errorf("%s: %+v\n%s", id, rec, errb.String())
		}
	}
}

// Hermes carries an interrupted update on after it starts, once it may: not under the kill switch, not before Docker answers, not while an update
// runs here, and a group's only when each of its backups has said since the start that it does not serve it.
func TestHermesCarriesOnAnInterruptedUpdateAfterItStarts(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	ctx := context.Background()
	var noDocker error
	killed := false
	l.killed = func() bool { return killed }
	resumed := []string{}
	l.homeResume = func(_ context.Context, group string, _, _ io.Writer) int { resumed = append(resumed, group); return 0 }
	r := &updateResumer{l: l, docker: func(context.Context) error { return noDocker }, started: time.Now(), logf: t.Logf}
	if !r.look(ctx) {
		t.Error("nothing to carry on: nothing to wait for")
	}
	p := interrupt(t, l, "joplin", "start ")
	c.log = nil
	waits := func(why string) {
		t.Helper()
		if r.look(ctx) || len(c.log) != 0 {
			t.Errorf("%s: it waits: %v", why, c.log)
		}
	}
	killed = true
	waits("under the kill switch")
	killed, noDocker = false, errors.New("no socket")
	waits("without Docker")
	noDocker = nil
	_, release, err := holdUpdates(ctx, updateLockPath(), 0)
	if err != nil {
		t.Fatal(err)
	}
	waits("while an update runs")
	release()
	// a group's update beside it
	g := pendingOf("update-a-pocket-id-x", []update.HomeItem{{Service: "pocket-id"}})
	b, _ := json.Marshal(g)
	os.WriteFile(pendingPath("a"), b, 0o600)
	l.db.CreatePlan(ctx, state.Plan{ID: g.ID, Group: "a", Kind: "update", Steps: []string{"x"}, Created: time.Now()})
	l.db.SetGroupMarker(ctx, state.GroupMarker{Group: "a", Seen: r.started.Add(-time.Minute)})
	if r.look(ctx) || len(resumed) != 0 {
		t.Errorf("the backup was last heard before the start: %v", resumed)
	}
	if rec, _ := l.db.GetPlan(ctx, p.ID); rec.Status != state.PlanDone {
		t.Errorf("the service outside the groups does not wait for that: %+v", rec)
	}
	l.db.SetGroupMarker(ctx, state.GroupMarker{Group: "a", Seen: time.Now().Add(time.Second)})
	if !r.look(ctx) || strings.Join(resumed, ",") != "a" {
		t.Errorf("heard: %v", resumed)
	}
}
