// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// A service whose update failed and could not be undone is skipped, not the end of the run, and is on /problems until a person releases it. The
// version that failed stays held then.
func TestAFailedUpdateIsSkippedUntilAPersonReleasesIt(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	ctx := context.Background()
	offer(l, "new", "w1")
	c.during = func(what string) error {
		if what == "up" {
			return errors.New("no space left")
		}
		return nil
	}
	if _, ended, text, code := night(t, l, c, "all"); ended != "joplin failed" || code != 1 || !strings.Contains(text, "then `hermes update resolve joplin`") {
		t.Fatalf("a new failure ends the run: %d %s\n%s", code, ended, text)
	}
	c.during = nil
	did, ended, text, code := night(t, l, c, "all")
	if ended != "joplin refused,wakapi applied" || code != 1 || strings.Contains(did, "joplin joplin") {
		t.Errorf("the next run goes on without it: %d %s after %s\n%s", code, ended, did, text)
	}
	problems := updateProblems(l.m, "atlas", l.db)
	if got := problems(ctx); len(got) != 1 || !strings.Contains(got[0], "the update of joplin failed and needs a person: `hermes update resolve joplin`") {
		t.Errorf("problems: %q", got)
	}

	mf := filepath.Join(l.home, "m.yaml")
	os.WriteFile(mf, []byte(localManifest), 0o600)
	resolve := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"update", "resolve", "--manifest", mf, "--host", "atlas", "--state", filepath.Join(l.home, "state.db")}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}
	code, text = resolve("joplin")
	for _, want := range []string{"(update) failed on ", "no space left", "its data from before: ", "Nothing was changed"} {
		if code != 0 || !strings.Contains(text, want) {
			t.Errorf("%d: want %q in\n%s", code, want, text)
		}
	}
	if got := problems(ctx); len(got) != 1 {
		t.Errorf("shown only: %q", got)
	}
	if code, text = resolve("joplin", "--yes"); code != 0 || !strings.Contains(text, "joplin is released") {
		t.Errorf("%d %s", code, text)
	}
	plans, _ := l.db.Plans(ctx, "service:joplin", 1)
	if len(plans) != 1 || plans[0].Status != state.PlanUndone || !strings.Contains(plans[0].Error, "released by a person") || !strings.Contains(plans[0].Error, "no space left") {
		t.Errorf("%+v", plans)
	}
	if evs, _ := l.db.FailoverEvents(ctx, "service:joplin", time.Time{}, 0); len(evs) == 0 || !strings.Contains(evs[0].Detail+evs[len(evs)-1].Detail, "released by a person") {
		t.Errorf("an event: %+v", evs)
	}
	if got := problems(ctx); len(got) != 0 {
		t.Errorf("released: %q", got)
	}
	for args, want := range map[string]string{"joplin": "no update holds joplin on atlas", "nope": "no service and no group \"nope\"", "": "usage: "} {
		if code, text := resolve(strings.Fields(args)...); code == 0 || !strings.Contains(text, want) {
			t.Errorf("%q: %d %s", args, code, text)
		}
	}
	offer(l, "new", "w1")
	if did, _, text, code := night(t, l, c, "all"); code != 0 && strings.Contains(did, "joplin joplin") || !strings.Contains(text, "REJECTED") {
		t.Errorf("the version that failed is not tried again by itself: %d %s\n%s", code, did, text)
	}
	if _, ended, text, code := night(t, l, c, "joplin"); ended != "joplin applied" || code != 0 {
		t.Errorf("named: %d %s\n%s", code, ended, text)
	}
}

// What a person can release: a group's update by the group or its service, the rollback of a pair's copy that nothing carries on. Not a failover
// plan, nor an update that is carried on by itself.
func TestWhatUpdateResolveReleases(t *testing.T) {
	l, _, _ := newLocalUpdate(t)
	ctx := context.Background()
	at := time.Now().Add(-time.Hour)
	put := func(id, group, kind, status string) {
		t.Helper()
		at = at.Add(time.Minute)
		if err := l.db.CreatePlan(ctx, state.Plan{ID: id, Group: group, Kind: kind, Steps: []string{"x"}, Created: at}); err != nil {
			t.Fatal(err)
		}
		if err := l.db.UpdatePlan(ctx, id, 0, status, "", at); err != nil {
			t.Fatal(err)
		}
	}
	resolve := func(target string) (int, string) {
		var out, errb bytes.Buffer
		code := resolveUpdate(ctx, l.m, "atlas", l.db, target, true, &out, &errb)
		return code, out.String() + errb.String()
	}
	put("a-failback-1", "a", "failback", state.PlanFailed)
	if code, text := resolve("a"); code != 1 || !strings.Contains(text, "is not an update") {
		t.Errorf("a failback: %d %s", code, text)
	}
	put("update-a-pocket-id-20261224T033000", "a", "update", state.PlanFailed)
	if p := homeProblems(ctx, "a", "atlas", l.db); len(p) != 1 || !strings.Contains(p[0], "`hermes update resolve a`") {
		t.Errorf("%q", p)
	}
	var out, errb bytes.Buffer
	if code := updateHomeDB(ctx, l.m, "a", "atlas", l.db, nil, true, false, &out, &errb); code != codeGoOn || !strings.Contains(errb.String(), "needs a person") {
		t.Errorf("a held group does not end the host's run: %d %s", code, errb.String())
	}
	if code, text := resolve("pocket-id"); code != 0 || !strings.Contains(text, "pocket-id is updated with group a") {
		t.Errorf("a group's service: %d %s", code, text)
	}
	if p := homeProblems(ctx, "a", "atlas", l.db); len(p) != 0 {
		t.Errorf("%q", p)
	}
	put("rollback-wakapi-20261224T033000", "service:wakapi", "update-rollback", state.PlanRunning)
	problems := updateProblems(l.m, "atlas", l.db)
	if got := problems(ctx); len(got) != 1 || !strings.Contains(got[0], "the rollback of wakapi was cut off and needs a person") {
		t.Errorf("%q", got)
	}
	if code, text := resolve("wakapi"); code != 0 {
		t.Errorf("a rollback nothing carries on: %d %s", code, text)
	}
	p := interrupt(t, l, "joplin", "start ")
	if code, text := resolve("joplin"); code != 1 || !strings.Contains(text, "carries it on") {
		t.Errorf("an interrupted update: %d %s", code, text)
	}
	if got := problems(ctx); len(got) != 1 || !strings.Contains(got[0], "was cut off at step") {
		t.Errorf("said once: %q", got)
	}
	if rec, _ := l.db.GetPlan(ctx, p.ID); rec.Status != state.PlanRunning {
		t.Errorf("%+v", rec)
	}
	_, release, err := holdUpdates(ctx, updateLockPath(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if code, text := resolve("wakapi"); code != 1 || !strings.Contains(text, "another update runs") {
		t.Errorf("while one runs: %d %s", code, text)
	}
}

// An interrupted update whose steps this Hermes plans otherwise (its manifest or itself changed since) cannot be carried on. It ends failed: its
// service waits for a person, who can release it, and the other services do not wait.
func TestAnInterruptedUpdateThatCannotBeCarriedOnWaitsForAPerson(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	ctx := context.Background()
	p := interrupt(t, l, "joplin", "start ")
	l.updater.Pages = filepath.Join(l.home, "pages") // two steps more than the plan that was cut off
	c.log = nil
	if _, ended, text, code := night(t, l, c, "all"); code != 1 || !strings.Contains(ended, "joplin failed") || !strings.Contains(text, "cannot be carried on from step 6 of 8") {
		t.Errorf("%d %s\n%s", code, ended, text)
	}
	if rec, _ := l.db.GetPlan(ctx, p.ID); rec.Status != state.PlanFailed || rec.Done != 5 {
		t.Errorf("%+v", rec)
	}
	if did, ended, text, code := night(t, l, c, "all"); ended != "joplin refused,wakapi applied" || code != 1 || strings.Contains(did, "joplin joplin") {
		t.Errorf("the next run goes on without it: %d %s after %s\n%s", code, ended, did, text)
	}
	if got := updateProblems(l.m, "atlas", l.db)(ctx); len(got) != 1 || !strings.Contains(got[0], "`hermes update resolve joplin`") {
		t.Errorf("problems: %q", got)
	}
	var out, errb bytes.Buffer
	if code := resolveUpdate(ctx, l.m, "atlas", l.db, "joplin", true, &out, &errb); code != 0 {
		t.Errorf("%d %s", code, errb.String())
	}
}
