// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestFailoverPlansListsWhatThisHostRecorded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i, g := range []string{"a", "c"} {
		id := g + "-promote-1"
		db.CreatePlan(ctx, state.Plan{ID: id, Group: g, Kind: "promote", Steps: []string{"x", "y"}, Created: time.Unix(int64(i+1), 0)})
		db.UpdatePlan(ctx, id, 1, state.PlanFailed, "step 2 (y): no\nundoing step 1 (x): no", time.Unix(60, 0))
	}
	db.Close()
	var out, errOut bytes.Buffer
	if code := runFailover([]string{"plans", "--state", path}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "c-promote-1: step 2 (y): no; undoing step 1 (x): no") ||
		strings.Index(out.String(), "c-promote-1") > strings.Index(out.String(), "a-promote-1") {
		t.Errorf("%d %s %s", code, out.String(), errOut.String())
	}
	out.Reset()
	if code := runFailover([]string{"plans", "a", "--json", "--state", path}, &out, &errOut); code != 0 {
		t.Fatalf("%s", errOut.String())
	}
	var got []struct{ ID, Status string }
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got) != 1 || got[0].ID != "a-promote-1" || got[0].Status != "failed" {
		t.Errorf("%v %+v", err, got)
	}
}

func TestResolveRecordsWhatTheHostHolds(t *testing.T) {
	copyHere := []fence.Copy{{Service: "gitea", Compose: "gitea"}}
	for _, c := range []struct {
		name, kind string
		marker     string // its content ("" absent)
		copies     []fence.Copy
		at         string
		dnsErr     error
		want       string // the plan's status after, "" when refused
		says       string
	}{
		{name: "a promotion, nothing here", kind: "promote", at: "192.0.2.1", want: state.PlanUndone, says: "the group is not on heracles"},
		{name: "a promotion, all here", kind: "promote", marker: "2026-10-26T01:00:00Z\n", copies: copyHere, at: "192.0.2.2", want: state.PlanDone, says: "heracles holds the group"},
		{name: "a failback, all here", kind: "failback", marker: "2026-10-26T01:00:00Z\n", copies: copyHere, at: "192.0.2.2", want: state.PlanUndone, says: "heracles holds the group"},
		{name: "a failback, nothing here", kind: "failback", at: "192.0.2.1", want: state.PlanDone, says: "the group is not on heracles"},
		{name: "a copy still runs", kind: "promote", copies: copyHere, at: "192.0.2.1", says: "neither wholly here nor wholly away"},
		{name: "the target still points here", kind: "promote", at: "192.0.2.2", says: "neither wholly here nor wholly away"},
		{name: "the target cannot be read", kind: "promote", dnsErr: errors.New("Cloudflare down"), says: "Cloudflare down"},
		{name: "writes to reconcile", kind: "promote", marker: "2026-10-26T01:00:00Z\nsuperseded by atlas at 2026-10-26T02:00:00Z\n", at: "192.0.2.3", says: "superseded by atlas's promotion"},
		{name: "not a failover plan", kind: "update", at: "192.0.2.1", says: "only a promotion, a failback or a move"},
	} {
		dir := t.TempDir()
		db, err := state.Open(filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		db.CreatePlan(ctx, state.Plan{ID: "p", Group: "a", Kind: c.kind, Steps: []string{"x", "y"}, Created: time.Unix(1, 0)})
		db.UpdatePlan(ctx, "p", 1, state.PlanFailed, "why", time.Unix(2, 0))
		marker := filepath.Join(dir, "PROMOTED")
		if c.marker != "" {
			os.WriteFile(marker, []byte(c.marker), 0o644)
		}
		r := resolver{db: db, group: "a", self: "heracles", marker: marker, target: "edge1.example.dev", here: "192.0.2.2",
			copies: func(context.Context) ([]fence.Copy, error) { return c.copies, nil }, points: func(context.Context) (string, error) { return c.at, c.dnsErr }}
		var out, errOut bytes.Buffer
		code := r.resolve(ctx, "p", false, &out, &errOut)
		p, _ := db.GetPlan(ctx, "p")
		want := c.want
		if want == "" {
			want = state.PlanFailed
		}
		if (code == 0) != (c.want != "") || p.Status != want || !strings.Contains(out.String()+errOut.String(), c.says) {
			t.Errorf("%s: code %d, status %s (want %s)\n%s%s", c.name, code, p.Status, want, out.String(), errOut.String())
		}
		if c.want != "" && r.resolve(ctx, "p", false, &out, &errOut) == 0 {
			t.Errorf("%s: an ended plan is resolved again", c.name)
		}
		db.Close()
	}
}

func TestResolveUndoesOnlyTheLastPromotion(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for i, p := range []string{"old promote", "new promote", "later failback"} {
		id, kind, _ := strings.Cut(p, " ")
		db.CreatePlan(ctx, state.Plan{ID: id, Group: "a", Kind: kind, Steps: []string{"x"}, Created: time.Unix(int64(i+1), 0)})
		db.UpdatePlan(ctx, id, 0, state.PlanFailed, "why", time.Unix(9, 0))
	}
	undone := 0
	r := resolver{db: db, group: "a", undo: func(context.Context) error { undone++; return nil }}
	var out, errOut bytes.Buffer
	if code := r.resolve(ctx, "old", true, &out, &errOut); code == 0 || undone != 0 || !strings.Contains(errOut.String(), "new is") {
		t.Errorf("another promotion than the one named: %d, undone %d, %s", code, undone, errOut.String())
	}
	if code := r.resolve(ctx, "new", true, &out, &errOut); code != 0 || undone != 1 {
		t.Errorf("%d, undone %d, %s", code, undone, errOut.String())
	}
}

func TestACopyThatRanSinceThePromotionBeganIsKept(t *testing.T) {
	home := t.TempDir()
	m, err := manifest.Parse(strings.NewReader(receiveManifest))
	if err != nil {
		t.Fatal(err)
	}
	began := time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)
	ct := dockeract.Container{ID: "g", Name: "gitea", Labels: map[string]string{"com.docker.compose.project.working_dir": filepath.Join(home, "docker/gitea"), "com.docker.compose.service": "gitea"}}
	docker := &dockeract.Fake{}
	wasDocker, wasStarted := standbyDocker, containerStarted
	defer func() { standbyDocker, containerStarted = wasDocker, wasStarted }()
	standbyDocker = func() dockeract.API { return docker }
	for _, c := range []struct {
		state   string
		started time.Time
		err     error
		want    string
	}{
		{state: "running", started: began.Add(-time.Hour), want: "runs here"},
		{state: "exited", started: began.Add(time.Minute), want: "ran here at 2026-10-26 01:01 UTC"},
		{state: "exited", started: began.Add(-24 * time.Hour)}, // stopped since an earlier drill
		{state: "created"}, // never started
	} {
		ct.State = c.state
		docker.ContainerList = []dockeract.Container{ct}
		containerStarted = func(context.Context, string) (time.Time, error) { return c.started, nil }
		got, err := copiesRan(m, "a", "heracles", home)(context.Background(), began)
		if err != nil || (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s since %s: %q %v, want %q", c.state, c.started, got, err, c.want)
		}
	}
	containerStarted = func(context.Context, string) (time.Time, error) { return time.Time{}, errors.New("docker is gone") }
	if _, err := copiesRan(m, "a", "heracles", home)(context.Background(), began); err == nil {
		t.Error("when it cannot be told, that is an error, which keeps the copy")
	}
	// the live promotion's plan asks it
	b := groupPlans{m: m, group: "a", self: "heracles", home: home, runner: &executor.Runner{}}.backup()
	if b.Ran == nil {
		t.Error("the decider's plans do not look at it")
	}
}
