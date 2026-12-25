// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// While an update runs, another run on the host is refused: it neither carries on the update in progress nor starts one of its own, and the
// first ends as if it had been alone.
func TestASecondUpdateLeavesTheOneThatRunsAlone(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	second := 0
	c.during = func(what string) error {
		if what != "stop" || second > 0 {
			return nil
		}
		second++
		before := len(c.log)
		rep := &updateReport{}
		var out, errb bytes.Buffer
		if code := l.run(withReport(context.Background(), rep), "wakapi", true, false, &out, &errb); code != 1 || !strings.Contains(errb.String(), "another update runs on this host") {
			t.Errorf("exit %d: %s%s", code, out.String(), errb.String())
		}
		if len(rep.Notes) != 1 || len(c.log) != before {
			t.Errorf("notes %q, did %v", rep.Notes, c.log[before:])
		}
		// a look changes nothing, so it is not refused
		if code := l.run(context.Background(), "wakapi", false, false, &out, &errb); code != 0 {
			t.Errorf("a dry run meanwhile: %d %s", code, errb.String())
		}
		return nil
	}
	var out, errb bytes.Buffer
	if code := l.run(context.Background(), "joplin", true, false, &out, &errb); code != 0 || second != 1 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	want := "pull joplin/server@sha256:new,stop joplin joplin-app,joplin-db,backup,up joplin joplin-app,joplin-db"
	if got := strings.Join(c.log, ","); got != want {
		t.Errorf("the update:\n got %s\nwant %s", got, want)
	}
	// it is free again afterwards, and held once for a run and what it asks for itself
	ctx, release, err := holdUpdates(context.Background(), updateLockPath(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, again, err := holdUpdates(ctx, updateLockPath(), 0); err != nil {
		t.Errorf("the run holds it: %v", err)
	} else {
		again()
	}
	if _, _, err := holdUpdates(context.Background(), updateLockPath(), 0); !errors.Is(err, errUpdateBusy) {
		t.Errorf("another run: %v", err)
	}
	errb.Reset()
	if code := updateHomeDB(context.Background(), l.m, "a", "atlas", l.db, nil, true, false, &out, &errb); code != 1 || !strings.Contains(errb.String(), "group a: not now: another update runs") {
		t.Errorf("a group's home update: %d %s", code, errb.String())
	}
	release()
}

// A pair's copy does its part under its host's lock: the lead's own copy under the run's, another host's once the update that runs there has
// ended, and not at all when that takes too long.
func TestAPairsCopyWaitsForTheUpdateThatRunsOnItsHost(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	p := w.run.plan(ctx, "ntfy")
	atlas, lead := w.copies["atlas"], w.copies["heracles"]
	ctx, release, err := holdUpdates(ctx, filepath.Join(lead.data, updateLockName), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, busy, err := holdUpdates(context.Background(), filepath.Join(atlas.data, updateLockName), 0)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if result, detail := w.run.apply(ctx, p, &out, &errb); result != updRefused || !strings.Contains(detail, "atlas could not be prepared") || !strings.Contains(detail, "another update runs") {
		t.Fatalf("%s %s", result, detail)
	}
	if slices.ContainsFunc(w.log, func(s string) bool { return strings.HasSuffix(s, ": stop") }) {
		t.Errorf("nothing was stopped: %v", w.log)
	}
	b, err := atlas.agent.Pair(context.Background(), "heracles", api.PairRequest{Service: "ntfy", Phase: api.PairApply, Pair: "pair-ntfy-20261127T030000", Items: itemsJSON([]update.HomeItem{})})
	if err != nil || !strings.Contains(string(b), `"status":"refused"`) {
		t.Errorf("an apply that cannot start is refused, not unknown: %s %v", b, err)
	}
	atlas.agent.lockWait = time.Minute
	go func() { time.Sleep(300 * time.Millisecond); busy() }()
	if result, detail := w.run.apply(ctx, p, &out, &errb); result != updApplied {
		t.Fatalf("%s %s\n%s", result, detail, errb.String())
	}
	if plans, _ := atlas.db.Plans(ctx, "service:ntfy", 1); len(plans) != 1 || plans[0].Status != state.PlanDone {
		t.Errorf("%+v", plans)
	}
}

// A stopping Hermes waits for the part of a pair's update it is doing and begins no other, except to take a copy back while it still runs.
func TestAStoppingHermesFinishesItsPartOfAPairsUpdate(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	p := w.run.plan(ctx, "ntfy")
	atlas := w.copies["atlas"].agent
	started, goOn := make(chan struct{}), make(chan struct{})
	health := atlas.updater.Steps.Health
	atlas.updater.Steps.Health = func(ctx context.Context, c string) (string, error) {
		if started != nil {
			close(started)
			started = nil
			<-goOn
		}
		return health(ctx, c)
	}
	begun := started
	var out, errb bytes.Buffer
	ended := make(chan string)
	go func() { result, detail := w.run.apply(ctx, p, &out, &errb); ended <- result + " " + detail }()
	<-begun // Atlas waits for its new version to be healthy
	atlas.gate.stop()
	if atlas.gate.wait(50 * time.Millisecond) {
		t.Error("the phase in progress is waited for")
	}
	req := api.PairRequest{Service: "ntfy", Phase: api.PairApply, Pair: "pair-ntfy-20261127T030000", Items: itemsJSON([]update.HomeItem{})}
	if b, err := atlas.Pair(ctx, "heracles", req); err != nil || !strings.Contains(string(b), "hermes is stopping here") {
		t.Errorf("no other begins: %s %v", b, err)
	}
	waited := make(chan bool)
	go func() { waited <- atlas.gate.wait(time.Minute) }()
	close(goOn)
	if !<-waited {
		t.Error("it ended")
	}
	if got := <-ended; !strings.HasPrefix(got, updApplied) {
		t.Errorf("%s\n%s", got, errb.String())
	}
	if atlas.gate.enter(true) {
		t.Error("nothing begins once Hermes goes on to end")
	}
	var g phaseGate
	g.stop()
	if g.enter(false) || !g.enter(true) {
		t.Error("a rollback still begins while Hermes stops")
	}
	if g.leave(); !g.wait(0) {
		t.Error("nothing runs")
	}
}
