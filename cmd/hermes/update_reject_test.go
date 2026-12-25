// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// offer has the registry offer joplin's image and wakapi's by these digests.
func offer(l *localUpdate, joplin, wakapi string) {
	planner := l.planner
	l.planner = func(ids []string) *update.HomePlanner {
		h := planner(ids)
		h.Remote = func(_ context.Context, ref string) (string, error) {
			repo := strings.SplitN(ref, ":", 2)[0]
			switch repo {
			case "joplin/server":
				return repo + "@sha256:" + joplin, nil
			case "ghcr.io/muety/wakapi":
				return repo + "@sha256:" + wakapi, nil
			}
			return "x@sha256:old", nil
		}
		return h
	}
}

// night is one run of every service: what it did to the containers and how each service ended.
func night(t *testing.T, l *localUpdate, c *localCompose, target string) (did, ended, plan string, code int) {
	t.Helper()
	time.Sleep(1100 * time.Millisecond) // a plan's ID has the second it starts
	c.log = nil
	rep := &updateReport{}
	var out, errb bytes.Buffer
	code = l.run(withReport(context.Background(), rep), target, true, false, &out, &errb)
	var ends []string
	for _, o := range rep.Outcomes {
		ends = append(ends, o.Item.Service+" "+o.Result)
	}
	return strings.Join(c.log, ","), strings.Join(ends, ","), out.String() + errb.String(), code
}

// A version that was rolled back is not tried again every night, and does not keep the services after it from their updates: it is held until the
// registry offers another image, or the service is named.
func TestARolledBackVersionIsHeldAndTheRunGoesOn(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	offer(l, "new", "w1")
	health := l.updater.Steps.Health
	bad := true
	l.updater.Steps.Health = func(ctx context.Context, name string) (string, error) {
		if name == "wakapi" {
			return "healthy", nil
		}
		c.healthy = !bad
		return health(ctx, name)
	}
	l.updater.Tag = func(_ context.Context, image, _ string) error { c.tagNew = strings.Contains(image, "@"); return nil }
	l.updater.Running = func(ctx context.Context, _, compose string) (update.Running, error) {
		if rejectionOf(ctx, l.db, "joplin") == nil {
			t.Error("the version is held before the old one is judged: that may take minutes, and be cut off")
		}
		return update.Running{Container: compose, ImageID: "sha256:old", State: "running"}, nil
	}
	did, ended, text, code := night(t, l, c, "all")
	if ended != "joplin rolled-back,wakapi applied" || code != 1 {
		t.Fatalf("the first night: %d %s\n%s", code, ended, text)
	}
	if strings.Contains(text, "every update is done") {
		t.Errorf("not every one is:\n%s", text)
	}
	// the next night the registry has another image for wakapi, and for joplin the one that was rolled back
	offer(l, "new", "w2")
	did, ended, text, code = night(t, l, c, "all")
	if ended != "wakapi applied" || code != 0 || strings.Contains(did, "joplin") {
		t.Errorf("the second night: %d %s\n%s", code, ended, did)
	}
	if !strings.Contains(text, "REJECTED") || !strings.Contains(text, "`hermes update joplin` tries it again") || !strings.Contains(text, "1 rejected here") {
		t.Errorf("the plan says why:\n%s", text)
	}
	// named, it is tried again
	if _, ended, text, code = night(t, l, c, "joplin"); ended != "joplin rolled-back" || code != 1 {
		t.Errorf("named: %d %s\n%s", code, ended, text)
	}
	// another image is taken
	bad = false
	offer(l, "newer", "w2")
	if _, ended, text, _ = night(t, l, c, "all"); !strings.HasPrefix(ended, "joplin applied") {
		t.Errorf("a new image: %s\n%s", ended, text)
	}
}

// Only what the new version did is held against it: a pull that failed is tried again the next night.
func TestAFailedPullIsTriedAgain(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	pull := l.updater.Pull
	l.updater.Pull = func(_ context.Context, from string) error { return errors.New("the registry is down") }
	if _, ended, text, _ := night(t, l, c, "joplin"); ended != "joplin rolled-back" {
		t.Fatalf("%s\n%s", ended, text)
	}
	if rej := rejectionOf(context.Background(), l.db, "joplin"); rej != nil {
		t.Errorf("%+v", rej)
	}
	l.updater.Pull = pull
	if _, ended, text, code := night(t, l, c, "all"); code != 0 || !strings.HasPrefix(ended, "joplin applied") {
		t.Errorf("%d %s\n%s", code, ended, text)
	}
	for step, want := range map[string]bool{"start docker/x (x)": true, "wait for x to be healthy": true, "stop docker/x (x)": false, "pull x": false, "": false,
		"take down x's maintenance page": false} {
		if update.NewVersionFailed(step) != want {
			t.Errorf("%q: %v", step, !want)
		}
	}
}

// The images of one project are released together: a rejected one is tried again beside one that is new.
func TestAProjectIsHeldOnlyAsAWhole(t *testing.T) {
	db, err := state.Open(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	saveRejection(ctx, db, "immich", rejection{From: []string{"server@sha256:1", "ml@sha256:1"}, Why: "step 9: not healthy"})
	plan := func(server, ml string) (string, string) {
		p := update.HomePlan{Items: []update.HomeItem{{Service: "immich", Dir: "d", From: server, Action: update.HomeUpdate}, {Service: "immich", Dir: "d", From: ml, Action: update.HomeUpdate}}}
		holdRejected(ctx, db, &p)
		return p.Items[0].Action, p.Items[1].Action
	}
	if a, b := plan("server@sha256:1", "ml@sha256:1"); a != update.HomeRejected || b != update.HomeRejected {
		t.Errorf("%s %s", a, b)
	}
	if a, b := plan("server@sha256:2", "ml@sha256:1"); a != update.HomeUpdate || b != update.HomeUpdate {
		t.Errorf("%s %s", a, b)
	}
}

// A group's service that was rolled back does not end the host's run; one that needs a person does.
func TestARunGoesOnAfterAGroupsRollback(t *testing.T) {
	for code, want := range map[int]bool{codeGoOn: true, 1: false} {
		l, c, _ := newLocalUpdate(t)
		l.homeRun = func(context.Context, string, []string, bool, io.Writer, io.Writer) int { return code }
		did, ended, _, end := night(t, l, c, "all")
		if (ended != "") != want || end != 1 {
			t.Errorf("code %d: exit %d, %s after %s", code, end, ended, did)
		}
	}
}

// The lead holds a pair whose new version one copy could not run, until the registry offers another image or the service is named.
func TestAPairsRejectedVersionIsHeldOnItsLead(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	her := w.copies["heracles"]
	w.copies["atlas"].healthy = false
	var saved rejection
	w.run.reject = func(service string, r rejection) { saved = r; saveRejection(ctx, her.db, service, r) }
	p := w.run.plan(ctx, "ntfy")
	var out, errb bytes.Buffer
	if result, detail := w.run.apply(ctx, p, &out, &errb); result != updRolledBack || len(saved.From) != 1 || saved.From[0] != ntfyNew {
		t.Fatalf("%s %s: %+v", result, detail, saved)
	}
	l := &localUpdate{m: w.m, self: "heracles", db: her.db, pairs: w.run}
	paired := update.HomePlan{Items: []update.HomeItem{{Service: "ntfy", Compose: "ntfy", Action: update.HomePaired}}}
	plan, pairs := l.withPairs(ctx, paired, false)
	if len(pairs) != 1 || pairs[0].Action != update.HomeRejected || len(plan.Items) != 1 || plan.Items[0].Action != update.HomeRejected || !strings.Contains(plan.Items[0].Detail, "on atlas: ") {
		t.Errorf("held: %+v %+v", plan.Items, pairs)
	}
	if _, pairs = l.withPairs(ctx, paired, true); pairs[0].Action != update.HomeUpdate {
		t.Errorf("named: %+v", pairs[0])
	}
}
