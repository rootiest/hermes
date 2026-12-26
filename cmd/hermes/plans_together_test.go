// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// The plans of updates and of the failover groups run in one engine, on one record, under one lock per group: these tests have both kinds at once.

// cutOff is a home that comes back from a crash in the middle of an update of group a's gitea: a crash in the undo named by undo ("" for one before
// the step that begins with step).
type cutOff struct {
	db   *state.DB
	u    update.Updater
	c    *localCompose
	tags map[string]string
	p    pendingUpdate
	home string
	m    *manifest.Manifest
}

func newCutOff(t *testing.T, step, undo string) *cutOff {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := manifest.Parse(strings.NewReader(receiveManifest))
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	w := &cutOff{db: db, c: &localCompose{}, tags: map[string]string{"gitea/gitea:28": "sha256:old"}, home: home, m: m}
	crash := errors.New("the host dies")
	died := func() { panic(crash) }
	w.u = update.Updater{Group: "a", HomeDir: home, Pages: filepath.Join(home, "pages"), HealthTries: 1,
		Steps: &executor.Steps{Home: home, Compose: w.c, Root: updateRoot{&w.c.log}, Health: func(context.Context, string) (string, error) { return "unhealthy", nil },
			Sleep: func(context.Context, time.Duration) error { return nil }},
		Pull: func(context.Context, string) error { return nil },
		Tag:  func(_ context.Context, image, ref string) error { w.tags[ref] = image; return nil }}
	w.p = pendingOf("update-a-gitea-20261225T030000", []update.HomeItem{{Service: "gitea", Compose: "gitea", Dir: "docker/gitea", Ref: "gitea/gitea:28", Container: "gitea",
		OldID: "sha256:old", From: "gitea/gitea@sha256:new", Health: "docker", Paths: []string{"docker/gitea/data"}}})
	plan := w.u.PlanForAll(w.p.ID, w.p.all())
	hit := false
	for i, s := range plan.Steps {
		do, back := s.Do, s.Undo
		if step != "" && strings.HasPrefix(s.Name, step) {
			plan.Steps[i].Do = func(context.Context) error { hit = true; died(); return nil }
		} else {
			plan.Steps[i].Do = do
		}
		if undo != "" && strings.HasPrefix(s.Name, undo) {
			plan.Steps[i].Undo = func(ctx context.Context) error { hit = true; _ = back(ctx); died(); return nil } // done, not recorded
		}
	}
	if err := w.p.save(pendingPath("a")); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if r := recover(); r != nil && r != crash {
				panic(r)
			}
		}()
		_, _ = (&executor.Runner{DB: db}).Run(ctx, plan)
	}()
	rec, _ := db.GetPlan(ctx, w.p.ID)
	if !hit || rec == nil || rec.Status != state.PlanRunning || (undo != "") != (executor.DecodeUndoing(rec.Error) != nil) {
		t.Fatalf("cut off at %q%q: %+v", step, undo, rec)
	}
	w.c.log = nil
	w.u.Steps.Health = func(context.Context, string) (string, error) { return "healthy", nil }
	return w
}

func (w *cutOff) resume() (int, string) {
	var out, errb bytes.Buffer
	code := resumeUpdate(context.Background(), w.m, "a", "atlas", w.u, &executor.Runner{DB: w.db}, func(string) {}, &out, &errb)
	return code, out.String() + errb.String()
}

// The home died in the middle of an update, or of its rollback, and its group was promoted meanwhile. What the backup asks of the home is refused while the
// update is unsettled. The home then ends it without starting anything, on the data and the version from before: they are what the home serves when
// the promotion is undone, and what a failback replaces.
func TestAnUpdateCutOffWhileItsGroupIsPromotedIsPutBackBeforeTheGroupComesHome(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, step, undo string
		restored         bool
	}{
		{name: "before its data was archived", step: "back up "},
		{name: "before the new version started", step: "start ", restored: true},
		{name: "while the new version got healthy", step: "wait ", restored: true},
		{name: "in the undo of its start", undo: "start ", restored: true},
		{name: "in the restore", undo: "back up ", restored: true},
		{name: "in the start of the version from before", undo: "stop "},
		{name: "in the last undo", undo: "put up "},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newCutOff(t, c.step, c.undo)
			w.db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
			var calls []string
			r := &receiver{ctx: ctx, m: w.m, self: "atlas", home: w.home, db: w.db, runner: &executor.Runner{DB: w.db}, logf: t.Logf,
				steps: &executor.Steps{Home: w.home, Compose: recCompose{&calls}},
				build: func(rc failback.Receive, id string) (executor.Plan, error) {
					return executor.Plan{ID: id, Named: true, Group: rc.Group, Kind: failback.KindReceive, Steps: []executor.Step{
						{Name: "install", Do: func(context.Context) error { calls = append(calls, "install"); return nil }}}}, nil
				}}
			ended := func(look func() (api.ReceiveStatus, error)) api.ReceiveStatus {
				t.Helper()
				var st api.ReceiveStatus
				waitFor(t, func() bool { st, _ = look(); return st.Status != "starting" && st.Status != state.PlanRunning })
				return st
			}
			receive := func(ref string) api.ReceiveStatus {
				if _, err := r.Receive("a", "heracles", ref); err != nil {
					t.Fatal(err)
				}
				return ended(func() (api.ReceiveStatus, error) { return r.Status("a", "heracles", ref) })
			}
			start := func(ref string) api.ReceiveStatus {
				if _, err := r.Quiesce("a", "heracles", ref, true); err != nil {
					t.Fatal(err)
				}
				return ended(func() (api.ReceiveStatus, error) { return r.QuiesceStatus("a", "heracles", ref, true) })
			}
			for what, st := range map[string]api.ReceiveStatus{"a failback": receive("f-1"), "an undone promotion": start("u-1")} {
				if st.Status != "refused" || !strings.Contains(st.Error, w.p.ID) || len(calls) != 0 {
					t.Errorf("%s meets the unsettled update: %+v, did %v", what, st, calls)
				}
			}
			if code, text := w.resume(); code != 0 || !strings.Contains(text, "heracles serves group a now") {
				t.Fatalf("%d %s", code, text)
			}
			want := ""
			if c.restored {
				want = "stop gitea gitea,restore"
			}
			if got := strings.Join(w.c.log, ","); got != want {
				t.Errorf("did %q, want %q: nothing is started", got, want)
			}
			if w.tags["gitea/gitea:28"] != "sha256:old" || isFile(filepath.Join(w.u.Pages, "gitea")) || isFile(pendingPath("a")) {
				t.Errorf("the version from before, no page, nothing pending: %v", w.tags)
			}
			if rec, _ := w.db.GetPlan(ctx, w.p.ID); rec.Status != state.PlanUndone || rec.Done != 0 {
				t.Errorf("%+v", rec)
			}
			if held := rejectionOf(ctx, w.db, "gitea") != nil; held != (c.undo != "") {
				t.Errorf("a version that did not get healthy is remembered, one that was cut off is not: %v", held)
			}
			if st := start("u-2"); st.Status != state.PlanDone || strings.Join(calls, ",") != "up gitea" {
				t.Errorf("the home starts its services: %+v, did %v", st, calls)
			}
			if st := receive("f-2"); st.Status != state.PlanDone || strings.Join(calls, ",") != "up gitea,install" {
				t.Errorf("and receives the data: %+v, did %v", st, calls)
			}
		})
	}
}

// A withdrawal that fails is tried again, whether or not the update was being undone, and the group's failback waits for it.
func TestAWithdrawalThatFailsIsTriedAgain(t *testing.T) {
	ctx := context.Background()
	w := newCutOff(t, "", "back up ")
	w.db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
	w.c.during = func(string) error { return errors.New("no docker") }
	if code, text := w.resume(); code != 1 || !strings.Contains(text, "no docker") {
		t.Errorf("%d %s", code, text)
	}
	rec, _ := w.db.GetPlan(ctx, w.p.ID)
	if f := executor.DecodeUndoing(rec.Error); rec.Status != state.PlanRunning || f == nil || !strings.HasPrefix(f.Step, "wait for gitea") || !strings.Contains(f.Err, "not healthy") || !isFile(pendingPath("a")) {
		t.Errorf("kept, with what it was undone for: %+v", rec)
	}
	w.c.during = nil
	if code, text := w.resume(); code != 0 {
		t.Errorf("%d %s", code, text)
	}
	if rec, _ := w.db.GetPlan(ctx, w.p.ID); rec.Status != state.PlanUndone {
		t.Errorf("%+v", rec)
	}
	// steps this Hermes plans otherwise cannot be undone by it: a person's
	w = newCutOff(t, "", "back up ")
	w.db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
	w.u.Pages = ""
	if code, text := w.resume(); code != 1 || !strings.Contains(text, "cannot be undone further") || len(w.c.log) != 0 {
		t.Errorf("%d %s", code, text)
	}
	if rec, _ := w.db.GetPlan(ctx, w.p.ID); rec.Status != state.PlanFailed {
		t.Errorf("%+v", rec)
	}
}

// The group is home, or never left: the rollback that was cut off is finished, and the version from before runs on its data.
func TestAnUpdateCutOffInItsUndoIsUndoneFurtherAtHome(t *testing.T) {
	ctx := context.Background()
	for undo, want := range map[string]string{
		"start ":   "stop gitea gitea,stop gitea gitea,restore,up gitea gitea",
		"back up ": "stop gitea gitea,restore,up gitea gitea",
		"stop ":    "up gitea gitea",
		"put up ":  "",
	} {
		w := newCutOff(t, "", undo)
		if code, text := w.resume(); code != codeGoOn || !strings.Contains(text, "rolled back") {
			t.Errorf("%s: %d %s", undo, code, text)
		}
		if got := strings.Join(w.c.log, ","); got != want || w.tags["gitea/gitea:28"] != "sha256:old" {
			t.Errorf("%s: did %q, want %q, %v", undo, got, want, w.tags)
		}
		if rec, _ := w.db.GetPlan(ctx, w.p.ID); rec.Status != state.PlanUndone || !strings.Contains(rec.Error, "not healthy") {
			t.Errorf("%s: %+v", undo, rec)
		}
		if rejectionOf(ctx, w.db, "gitea") == nil {
			t.Errorf("%s: the version is not tried again by itself", undo)
		}
	}
}

// One backup that says it serves the group is enough for the home to withdraw its update: a failback waits for that, and the other backup may be down.
func TestTheHomeWithdrawsAnUpdateOnTheWordOfTheBackupThatServes(t *testing.T) {
	l, _, _ := newLocalUpdate(t)
	ctx := context.Background()
	g := l.m.FailoverGroups["a"]
	g.Backups = []string{"heracles", "hestia"}
	l.m.FailoverGroups["a"] = g
	var resumed []string
	well := 1
	l.homeResume = func(_ context.Context, group string, _, _ io.Writer) int {
		resumed = append(resumed, group)
		return well
	}
	r := &updateResumer{l: l, docker: func(context.Context) error { return nil }, started: time.Now(), logf: t.Logf}
	p := pendingOf("update-a-pocket-id-x", []update.HomeItem{{Service: "pocket-id"}})
	if err := p.save(pendingPath("a")); err != nil {
		t.Fatal(err)
	}
	l.db.CreatePlan(ctx, state.Plan{ID: p.ID, Group: "a", Kind: "update", Steps: []string{"x"}, Created: time.Now()})
	l.db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
	word := func(present bool, at time.Time) {
		l.db.SetGroupMarker(ctx, state.GroupMarker{Group: "a", Present: present, Seen: at})
	}
	word(true, r.started.Add(-time.Minute))
	if r.look(ctx) || len(resumed) != 0 {
		t.Errorf("a word from before the start: %v", resumed)
	}
	word(false, r.started.Add(time.Second))
	if r.look(ctx) || len(resumed) != 0 {
		t.Errorf("it does not serve, and the other is not heard: %v", resumed)
	}
	word(true, r.started.Add(time.Second))
	if r.look(ctx) || len(resumed) != 1 {
		t.Errorf("it serves: ended at once, and looked at again since that did not go well: %v", resumed)
	}
	well = 0
	if !r.look(ctx) || len(resumed) != 2 {
		t.Errorf("%v", resumed)
	}
}

// A word of a backup is recorded before the placement it changes. Between the two nothing is carried on or withdrawn: the group would be taken to be where it is not.
func TestAnUpdateWaitsForThePlacementToAgreeWithTheBackups(t *testing.T) {
	l, _, _ := newLocalUpdate(t)
	ctx := context.Background()
	g := l.m.FailoverGroups["a"]
	g.Backups = []string{"heracles", "hestia"}
	l.m.FailoverGroups["a"] = g
	r := &updateResumer{l: l, started: time.Now().Add(-time.Minute)}
	epoch := int64(0)
	for _, c := range []struct {
		owner            string
		heracles, hestia bool
		want             bool
	}{
		{"atlas", false, false, true},
		{"atlas", true, false, false},     // heracles has just been promoted
		{"atlas", false, true, false},     // so has hestia
		{"heracles", true, false, true},   // and is recorded
		{"heracles", false, false, false}, // the group has just come home
		{"heracles", false, true, false},  // hestia took it over
	} {
		epoch++
		l.db.SetPlacement(ctx, state.Placement{Group: "a", Owner: c.owner, Epoch: epoch, Since: time.Now()})
		l.db.SetGroupMarker(ctx, state.GroupMarker{Group: "a", Present: c.heracles, Seen: time.Now()})
		l.db.SetGroupMarker(ctx, state.GroupMarker{Group: "a", Host: "hestia", Present: c.hestia, Seen: time.Now()})
		if got := r.heard(ctx, "a"); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// An update that failed, and whose pending file a crash left, is history once another plan of the group has run: it is not undone over what that one brought.
func TestAFailedUpdateIsNotUndoneOverALaterPlan(t *testing.T) {
	ctx := context.Background()
	for _, later := range []bool{false, true} {
		w := newCutOff(t, "", "back up ")
		rec, _ := w.db.GetPlan(ctx, w.p.ID)
		w.db.UpdatePlan(ctx, w.p.ID, rec.Done, state.PlanFailed, "wait: no\nundoing step 5 (back up): no", time.Now())
		w.db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
		if later {
			w.db.CreatePlan(ctx, state.Plan{ID: "a-receive-f-1", Group: "a", Kind: failback.KindReceive, Steps: []string{"install"}, Created: rec.Created.Add(time.Minute)})
		}
		code, text := w.resume()
		if restored := strings.Contains(strings.Join(w.c.log, ","), "restore"); code != 0 || restored == later || isFile(pendingPath("a")) {
			t.Errorf("a later plan %v: %d %s, did %v", later, code, text, w.c.log)
		}
	}
}

// A withdrawal that can never end (its archive is gone) holds up the group's failback: /problems says how a person ends it, and the failback can go on then.
func TestAPersonReleasesAWithdrawalThatKeepsFailing(t *testing.T) {
	ctx := context.Background()
	w := newCutOff(t, "", "back up ")
	w.db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
	w.c.during = func(string) error { return errors.New("no archive") }
	if code, text := w.resume(); code != 1 {
		t.Fatalf("%d %s", code, text)
	}
	if got := updateProblems(w.m, "atlas", w.db)(ctx); len(got) != 1 || !strings.Contains(got[0], "`hermes update resolve a`") {
		t.Errorf("%q", got)
	}
	resolve := func(yes bool) (int, string) {
		var out, errb bytes.Buffer
		code := resolveUpdate(ctx, w.m, "atlas", w.db, "a", yes, &out, &errb)
		return code, out.String() + errb.String()
	}
	if code, text := resolve(false); code != 0 || !strings.Contains(text, "again by itself") || !isFile(pendingPath("a")) {
		t.Errorf("shown only: %d %s", code, text)
	}
	if code, text := resolve(true); code != 0 || isFile(pendingPath("a")) {
		t.Errorf("%d %s", code, text)
	}
	if run, _ := w.db.RunningPlan(ctx, "a"); run != nil {
		t.Errorf("it still holds the group: %+v", run)
	}
	if got := updateProblems(w.m, "atlas", w.db)(ctx); len(got) != 0 {
		t.Errorf("%q", got)
	}
}

// The update lock is the updates' own: a promotion or a receive neither takes it nor waits for it. An update of the group itself finds that plan running
// and starts nothing, and the two kinds never run in one group at once.
func TestAFailoverPlanDoesNotWaitForTheUpdateLock(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	gate := make(chan struct{})
	r, _ := testReceiver(t, "atlas", gate)
	held, release, err := holdUpdates(ctx, updateLockPath(), 0) // another service of the host is being updated
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := r.Receive("a", "heracles", "f-1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { run, _ := r.db.RunningPlan(ctx, "a"); return run != nil })
	if p := homeProblems(held, "a", "atlas", r.db); len(p) != 1 || !strings.Contains(p[0], "(receive) is running here") {
		t.Errorf("the group is not updated meanwhile: %q", p)
	}
	c := &localCompose{}
	u := update.Updater{Group: "a", HomeDir: home, HealthTries: 1, Steps: &executor.Steps{Home: home, Compose: c, Root: updateRoot{&c.log}},
		Pull: func(context.Context, string) error { c.log = append(c.log, "pull"); return nil }, Tag: func(context.Context, string, string) error { return nil }}
	p := pendingOf("update-a-gitea-1", []update.HomeItem{{Service: "gitea", Compose: "gitea", Dir: "docker/gitea", Ref: "gitea/gitea:28", Container: "gitea", Health: "docker"}})
	var out, errb bytes.Buffer
	if got := applyOne(held, u, &executor.Runner{DB: r.db}, func(string) {}, pendingPath("a"), p, &out, &errb); got != updRefused || len(c.log) != 0 || isFile(pendingPath("a")) {
		t.Errorf("an update that began its checks before the receive: %s, did %v\n%s", got, c.log, errb.String())
	}
	close(gate)
	waitFor(t, func() bool { st, _ := r.Status("a", "heracles", "f-1"); return st.Status == state.PlanDone })
	// a promotion on a backup whose own services are being updated
	promoted := false
	res, err := (&executor.Runner{DB: r.db}).Continue(ctx, executor.Plan{Group: "b", Kind: failback.KindPromote, Steps: []executor.Step{
		{Name: "start", Do: func(context.Context) error { promoted = true; return nil }}}})
	if err != nil || res.Status != state.PlanDone || !promoted {
		t.Errorf("%+v %v", res, err)
	}
	if _, _, err := holdUpdates(ctx, updateLockPath(), 0); !errors.Is(err, errUpdateBusy) {
		t.Errorf("the update still holds it: %v", err)
	}
}

// A failed update beside a failed promotion on one host: the list has both, each command ends its own kind and names the other one's for the other,
// and neither plan holds up what is not its own.
func TestAFailedUpdateBesideAFailedPromotion(t *testing.T) {
	l, _, _ := newLocalUpdate(t)
	ctx := context.Background()
	os.MkdirAll(dataDir(), 0o700)
	db, err := state.Open(defaultStatePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := time.Now().Add(-time.Hour)
	put := func(id, group, kind, status, text string) {
		t.Helper()
		at = at.Add(time.Minute)
		if err := db.CreatePlan(ctx, state.Plan{ID: id, Group: group, Kind: kind, Steps: []string{"x", "y"}, Created: at}); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdatePlan(ctx, id, 1, status, text, at); err != nil {
			t.Fatal(err)
		}
	}
	put("update-mattermost-1", "service:mattermost", "update", state.PlanFailed, "step 2 (y): no\nundoing step 1 (x): no space left")
	put("a-promote-1", "a", "promote", state.PlanFailed, "step 2 (y): no room\nundoing step 1 (x): Cloudflare down")
	put("update-b-hub-1", "b", "update", state.PlanRunning, `undoing: {"step":"y","err":"step 2 (y): hub is not healthy"}`)
	mf := filepath.Join(l.home, "m.yaml")
	os.WriteFile(mf, []byte(localManifest), 0o600)
	do := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		return code, out.String() + errb.String()
	}
	code, text := do("failover", "plans")
	for _, want := range []string{"update-mattermost-1", "a-promote-1: step 2 (y): no room; undoing step 1 (x): Cloudflare down", "update-b-hub-1: being undone: step 2 (y): hub is not healthy"} {
		if code != 0 || !strings.Contains(text, want) {
			t.Errorf("%d: want %q in\n%s", code, want, text)
		}
	}
	problems := updateProblems(l.m, "heracles", db)(ctx)
	if text := strings.Join(problems, "\n"); len(problems) != 2 || !strings.Contains(text, "`hermes update resolve mattermost`") || !strings.Contains(text, "`hermes update resolve b`") || strings.Contains(text, "a-promote-1") {
		t.Errorf("the updates' lines are the updates': %q", problems)
	}
	on := []string{"--manifest", mf, "--host", "heracles"}
	if code, text := do(append([]string{"failover", "resolve", "update-mattermost-1"}, on...)...); code != 1 || !strings.Contains(text, "`hermes update resolve mattermost`") {
		t.Errorf("%d %s", code, text)
	}
	if code, text := do(append([]string{"update", "resolve", "--yes", "a"}, on...)...); code != 1 || !strings.Contains(text, "`hermes failover resolve a-promote-1`") {
		t.Errorf("%d %s", code, text)
	}
	if p := homeProblems(ctx, "a", "atlas", db); len(p) != 1 || !strings.Contains(p[0], "`hermes failover resolve a-promote-1`") {
		t.Errorf("%q", p)
	}
	if code, text := do(append([]string{"update", "resolve", "--yes", "mattermost"}, on...)...); code != 0 {
		t.Errorf("%d %s", code, text)
	}
	if rec, _ := db.GetPlan(ctx, "a-promote-1"); rec.Status != state.PlanFailed {
		t.Errorf("the promotion is as it was: %+v", rec)
	}
	// the decider finishes the promotion's undo whatever the updates left
	var did []string
	p := executor.Plan{Group: "a", Kind: "promote", Steps: []executor.Step{
		{Name: "x", Do: func(context.Context) error { did = append(did, "x"); return nil }, Undo: func(context.Context) error { did = append(did, "undo x"); return nil }},
		{Name: "y", Do: func(context.Context) error { did = append(did, "y"); return nil }}}}
	if res, err := (&executor.Runner{DB: db}).Continue(ctx, p); err != nil || res.Status != state.PlanDone || strings.Join(did, ",") != "undo x,x,y" {
		t.Errorf("%+v %v %v", res, err, did)
	}
	// a failed update of the group does not count as a plan of the promotion's
	put("update-a-pocket-id-2", "a", "update", state.PlanFailed, "no")
	if left, rec, err := (&executor.Runner{DB: db}).Left(ctx, p); err != nil || left != executor.LeftNothing || rec == nil || rec.Kind != "promote" {
		t.Errorf("%v %+v %v", left, rec, err)
	}
}

// Hermes stops while it promotes a group, carries on an update and does its part of a pair's: each has its time, all at once, and what does not end is
// left as it is, in one record, to be carried on.
func TestAStoppingHermesWaitsForBothKindsOfPlan(t *testing.T) {
	for _, inTime := range []bool{true, false} {
		t.Run(fmt.Sprintf("in time %v", inTime), func(t *testing.T) {
			l, c, _ := newLocalUpdate(t)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			p := interrupt(t, l, "joplin", "start ")
			goOn, left := make(chan struct{}), make(chan struct{})
			updating, promoting := make(chan struct{}), make(chan struct{})
			c.during = func(what string) error {
				if what == "up" {
					c.during = nil
					close(updating)
					<-goOn
				}
				return nil
			}
			every := updateResumeEvery
			updateResumeEvery = time.Millisecond
			defer func() { updateResumeEvery = every }()
			r := &updateResumer{l: l, docker: func(context.Context) error { return nil }, started: time.Now(), logf: t.Logf}
			resumed := make(chan struct{})
			go func() { defer close(resumed); r.run(ctx) }()

			db := l.db
			undone := false
			promote := executor.Plan{Group: "a", Kind: failback.KindPromote, Steps: []executor.Step{
				{Name: "mark", Do: func(context.Context) error { return nil }, Undo: func(context.Context) error { undone = true; return nil }},
				{Name: "start", Do: func(ctx context.Context) error {
					close(promoting)
					select {
					case <-goOn:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}}}}
			took := filepath.Join(t.TempDir(), "takeover")
			if err := failover.WriteTakeover(took, failover.Takeover{Since: time.Now().Add(-time.Hour), By: "test"}); err != nil {
				t.Fatal(err)
			}
			grace := time.Minute
			if !inTime {
				grace = 50 * time.Millisecond
			}
			var notes []string
			began := false
			live := &failover.Live{Group: "a", Config: failover.Config{Group: "a", Home: "Atlas", Backup: "Heracles", What: "Gitea"}, File: took, DB: db, Grace: grace,
				Observe: func(context.Context) failover.Obs {
					return failover.Obs{HTTP: failover.Up, Tailscale: failover.Up, Pool: failover.PoolHealthy}
				},
				Do: failover.Actions{Notify: func(n failover.Note) { notes = append(notes, n.Title) }, Status: func(string, string) {},
					Left: func(context.Context, bool) (failover.Left, string) {
						if began {
							return failover.LeftNothing, ""
						}
						began = true
						return failover.LeftBegun, ""
					},
					Promote: func(ctx context.Context) error {
						res, err := (&executor.Runner{DB: db}).Continue(ctx, promote)
						if err == nil && res.Status != state.PlanDone {
							err = res.Err
						}
						if err != nil {
							return planFailure(failback.KindPromote, res, err)
						}
						return nil
					}}}
			decided := make(chan struct{})
			go func() { defer close(decided); live.Run(ctx) }()

			var gate phaseGate
			if !gate.enter(false) {
				t.Fatal("open")
			}
			<-updating
			<-promoting
			stop()
			until := time.Now().Add(grace)
			waited := false
			go func() {
				endPlans(until, &gate, func() {
					if gate.enter(false) {
						t.Error("no part of a pair's update begins while the others are waited for")
					}
				}, func(until time.Time) {
					select {
					case <-resumed:
					case <-time.After(time.Until(until)):
					}
				}, func() { <-decided; waited = true })
				close(left)
			}()
			if inTime {
				select {
				case <-left:
					t.Fatal("the plans are waited for")
				case <-time.After(50 * time.Millisecond):
				}
				close(goOn)
				<-resumed
				<-decided
				select {
				case <-left:
					t.Fatal("the part of a pair's update is waited for too")
				case <-time.After(50 * time.Millisecond):
				}
				gate.leave()
			}
			select {
			case <-left:
			case <-time.After(20 * time.Second):
				t.Fatal("it does not end")
			}
			if gate.enter(true) {
				t.Error("nothing begins any more")
			}
			if !waited {
				t.Error("the promotion is not waited for")
			}
			bg := context.Background()
			recs, _ := db.Plans(bg, "a", 1)
			rec, _ := db.GetPlan(bg, p.ID)
			if inTime {
				if len(recs) != 1 || recs[0].Status != state.PlanDone || rec.Status != state.PlanDone || !slices.Contains(notes, "Heracles took over Gitea") {
					t.Errorf("both ended, and were said: %+v %+v %v", recs, rec, notes)
				}
				return
			}
			if len(recs) != 1 || recs[0].Status != state.PlanRunning || recs[0].Done != 1 || undone || len(notes) != 0 {
				t.Errorf("the promotion is left as a crash leaves it, and nobody is told: %+v %v %v", recs, undone, notes)
			}
			if rec.Status != state.PlanRunning || executor.DecodeUndoing(rec.Error) != nil || !isFile(localPendingPath("joplin")) {
				t.Errorf("so is the update: %+v", rec)
			}
			close(goOn) // the process would be gone by now
			<-resumed
			// the next start carries both on
			promote.Steps[1].Do = func(context.Context) error { return nil }
			if res, err := (&executor.Runner{DB: db}).Continue(bg, promote); err != nil || res.ID != recs[0].ID || res.Status != state.PlanDone {
				t.Errorf("%+v %v", res, err)
			}
		})
	}
}

// The rollback of a pair's copy that a restart cut off is carried on by its host, from wherever it was, as an update is: the copy is stopped before its
// data is touched, and ends on its version from before.
func TestTheRollbackOfAPairsCopyIsCarriedOn(t *testing.T) {
	ctx := context.Background()
	names := func() []string {
		w := newPairWorld(t, "heracles")
		p := w.run.plan(ctx, "ntfy")
		return w.copies["atlas"].agent.updater.RollbackPlanFor("rollback-ntfy-1", "update-ntfy-1", p.Updates("atlas")).Names()
	}()
	for at := range names {
		w := newPairWorld(t, "heracles")
		p := w.run.plan(ctx, "ntfy")
		w.copies["heracles"].healthy = false
		atlas := w.copies["atlas"]
		inner := w.run.ask
		w.run.ask = func(ctx context.Context, host string, req api.PairRequest) (json.RawMessage, error) {
			if req.Phase == api.PairRollback {
				items := p.Updates("atlas")
				stamp := update.PairStamp("ntfy", req.Pair)
				pend := pendingOf(update.PairRollbackID("ntfy", stamp), items)
				pend.Of = update.PairUpdateID("ntfy", stamp)
				plan := atlas.agent.updater.RollbackPlanFor(pend.ID, pend.Of, items)
				for _, s := range plan.Steps[:at] {
					if err := s.Do(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if err := pend.save(filepath.Join(atlas.data, rollbackPendingPrefix+"ntfy.json")); err != nil {
					t.Fatal(err)
				}
				atlas.db.CreatePlan(ctx, state.Plan{ID: pend.ID, Group: plan.Group, Kind: plan.Kind, Steps: plan.Names(), Created: time.Now().Add(time.Minute)})
				atlas.db.UpdatePlan(ctx, pend.ID, at, state.PlanRunning, "", time.Now())
				return nil, errors.New("connection reset by peer")
			}
			return inner(ctx, host, req)
		}
		var out, errb bytes.Buffer
		if result, detail := w.run.apply(ctx, p, &out, &errb); result != updFailed || !strings.Contains(detail, "needs a person") {
			t.Fatalf("%s: the lead does not know the end: %s %s", names[at], result, detail)
		}
		// Atlas's Hermes starts again, and Docker had started the containers it had
		home := t.TempDir()
		t.Setenv("HOME", home)
		os.MkdirAll(filepath.Dir(dataDir()), 0o700)
		if err := os.Symlink(atlas.data, dataDir()); err != nil {
			t.Fatal(err)
		}
		l := &localUpdate{m: w.m, self: "atlas", home: atlas.home, db: atlas.db, updater: atlas.agent.updater, killed: func() bool { return false }}
		if got := updateProblems(w.m, "atlas", atlas.db)(ctx); len(got) != 1 || !strings.Contains(got[0], "the rollback of ntfy was cut off") || !strings.Contains(got[0], "the next hermes update carries it on") {
			t.Errorf("%s: %q", names[at], got)
		}
		w.log = nil
		r := &updateResumer{l: l, docker: func(context.Context) error { return nil }, started: time.Now(), logf: t.Logf}
		if !r.look(ctx) {
			t.Errorf("%s: nothing is left to wait for", names[at])
		}
		plans, _ := atlas.db.Plans(ctx, "service:ntfy", 1)
		if len(plans) != 1 || plans[0].Kind != "update-rollback" || plans[0].Status != state.PlanDone || atlas.running != "old" {
			t.Errorf("%s: %+v, runs %s", names[at], plans, atlas.running)
		}
		if len(w.log) == 0 || w.log[0] != "atlas: stop" || w.log[len(w.log)-1] != "atlas: up old" {
			t.Errorf("%s: stopped before its data is touched, then started: %v", names[at], w.log)
		}
		if got := updateProblems(w.m, "atlas", atlas.db)(ctx); len(got) != 0 {
			t.Errorf("%s: %q", names[at], got)
		}
	}
}

// An update whose steps could not be recorded stays pending: what was done is carried on, not forgotten.
func TestAnUpdateThatCouldNotBeRecordedStaysPending(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	p := interrupt(t, l, "joplin", "start ")
	path := filepath.Join(l.home, "state.db")
	c.during = func(what string) error {
		if what == "up" {
			l.db.Close() // the disk refuses writes from here on
		}
		return nil
	}
	var out, errb bytes.Buffer
	if got := applyOne(context.Background(), l.updater, l.runner(), func(string) {}, localPendingPath("joplin"), p, &out, &errb); got != updFailed || !isFile(localPendingPath("joplin")) || !strings.Contains(errb.String(), "carries it on") {
		t.Errorf("%s\n%s", got, errb.String())
	}
	c.during = nil
	db, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l.db = db
	if code := l.resume(context.Background(), &out, &errb); code != 0 {
		t.Errorf("%d %s", code, errb.String())
	}
	if rec, _ := db.GetPlan(context.Background(), p.ID); rec.Status != state.PlanDone {
		t.Errorf("%+v", rec)
	}
}
