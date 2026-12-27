// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/placement"
	"git.rootiest.dev/rootiest/hermes/internal/selffence"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// selfFenceRig is a self-fence over a fake world: a clock, whether the home is cut off, what the decider says, and the copies running.
type selfFenceRig struct {
	s        *selfFencer
	now      time.Time
	cut      bool
	decider  *selffence.Placement
	running  []fence.Copy
	stopErr  error
	events   []string
	notified []string
}

func newSelfFenceRig(t *testing.T, mode string) *selfFenceRig {
	r := &selfFenceRig{now: time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC),
		running: []fence.Copy{{Service: "gitea", Dir: "/h/docker/gitea", Compose: "gitea"}, {Service: "memos", Dir: "/h/docker/memos", Compose: "memos"}}}
	r.s = &selfFencer{group: "a", home: "atlas", mode: mode, after: 2 * time.Minute, file: filepath.Join(t.TempDir(), "selffence-a.json"),
		look: func(context.Context, bool) selffence.Facts {
			if r.cut {
				return selffence.Facts{Now: r.now}
			}
			return selffence.Facts{Now: r.now, Internet: true, Decider: true, Placement: r.decider}
		},
		copies: func(context.Context) ([]fence.Copy, error) { return append([]fence.Copy(nil), r.running...), nil },
		stop: func(_ context.Context, cs []fence.Copy) error {
			if r.stopErr != nil {
				return r.stopErr
			}
			r.running = nil
			return nil
		},
		start:  func(_ context.Context, cs []fence.Copy) error { r.running = append(r.running, cs...); return nil },
		killed: func() bool { return false },
		record: func(_ context.Context, d string) { r.events = append(r.events, d) },
		notify: func(title, _ string, critical bool) { r.notified = append(r.notified, title) },
	}
	r.decider = &selffence.Placement{Owner: "atlas", Since: r.now.Add(-24 * time.Hour), Age: 24 * time.Hour}
	return r
}

// run looks every 15 s for d.
func (r *selfFenceRig) run(t *testing.T, d time.Duration) {
	t.Helper()
	for end := r.now.Add(d); r.now.Before(end); r.now = r.now.Add(15 * time.Second) {
		if _, err := r.s.check(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheSelfFenceStopsWhatRunsAndStartsOnlyThatAgain(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.run(t, time.Minute) // connected: nothing
	r.cut = true
	r.run(t, 3*time.Minute)
	if len(r.running) != 0 || len(r.notified) != 1 || !strings.Contains(r.notified[0], "atlas stopped its copies of group a") {
		t.Fatalf("cut off 3 min: stopped, the owner told once: %v %v", r.running, r.notified)
	}
	rec, _ := readSelfFence(r.s.file)
	if !rec.State.Fenced || len(rec.Stopped) != 2 {
		t.Fatalf("the record says what it stopped: %+v", rec)
	}
	r.cut = false
	r.run(t, 30*time.Second)
	if len(r.running) != 2 || len(r.notified) != 2 || !strings.Contains(strings.Join(r.events, "|"), "started gitea/gitea, memos/memos again") {
		t.Fatalf("the decider says the group did not move: its two copies run again: %v %v", r.running, r.events)
	}
	if rec, _ = readSelfFence(r.s.file); rec.State.Fenced || len(rec.Stopped) != 0 {
		t.Errorf("and the record is clear: %+v", rec)
	}
}

func TestAFailedStopIsTriedAgainAndAMoveIsLetGo(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.cut, r.stopErr = true, errors.New("docker is not answering")
	r.run(t, 2*time.Minute+30*time.Second)
	if len(r.running) != 2 || len(r.notified) != 0 || !strings.Contains(strings.Join(r.events, "|"), "failed (tried again") {
		t.Fatalf("a stop that fails is said and changes nothing: %v %v", r.running, r.events)
	}
	r.stopErr = nil
	r.run(t, 15*time.Second)
	if len(r.running) != 0 {
		t.Fatal("the next look stops them")
	}
	// back, and the decider says the backup holds the group: it starts nothing
	r.cut, r.decider = false, &selffence.Placement{Owner: "heracles", Since: r.now, Marker: true}
	r.run(t, 30*time.Second)
	if len(r.running) != 0 || !strings.Contains(strings.Join(r.events, "|"), "let go of") {
		t.Errorf("the group moved: nothing starts, the failback has them: %v %v", r.running, r.events)
	}
}

func TestADryRunSaysWhatItWouldDoAndDoesNothing(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeDryRun)
	r.cut = true
	r.run(t, 3*time.Minute)
	r.cut = false
	r.run(t, 30*time.Second)
	got := strings.Join(r.events, "|")
	if len(r.running) != 2 || len(r.notified) != 0 || !strings.Contains(got, "would stop gitea/gitea, memos/memos (dry run)") || !strings.Contains(got, "would start") {
		t.Errorf("a dry run: %v %v %q", r.running, r.notified, got)
	}
}

func TestTheSelfFenceRemembersAcrossARestart(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.cut = true
	r.run(t, 3*time.Minute)
	// the daemon restarts: a new self-fencer on the same file
	file := r.s.file
	r2 := newSelfFenceRig(t, selffence.ModeOn)
	r2.s.file, r2.now, r2.running, r2.cut = file, r.now, nil, false
	r2.run(t, 15*time.Second)
	if len(r2.running) != 2 {
		t.Errorf("the restarted daemon starts what the first one stopped: %v", r2.running)
	}
}

// The self-fence reads the decider's marker for the group asked about (docs/rollout/second-backup.md): atlas's single marker is group b's, and would be read as group
// c's once atlas decides c. A build with only the single marker is read by that, as before.
func TestTheDecidersMarkerIsReadByGroup(t *testing.T) {
	v := placement.View{Host: "atlas", Marker: &placement.Marker{Path: "docker/failover/PROMOTED-REV", Present: true},
		Markers: []placement.GroupMarker{{Group: "b", Present: true}, {Group: "c", Present: false}}}
	if deciderMarker(v, "c") || !deciderMarker(v, "b") {
		t.Error("each group's own word")
	}
	if deciderMarker(v, "a") {
		t.Error("a group the decider backs up none of: no marker")
	}
	old := placement.View{Host: "heracles", Marker: &placement.Marker{Present: true}}
	if !deciderMarker(old, "a") {
		t.Error("a build from before group markers: its one marker")
	}
}

// A home asks the deciders of a group with two backups whether they see the internet; a build from before the question answers without a word about it.
func TestTheDecidersAreAskedWhetherTheySeeTheInternet(t *testing.T) {
	old, decides := false, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		online := ""
		if r.URL.Query().Get("internet") == "1" && !old {
			online = `"internet": false, `
		}
		online += decides
		fmt.Fprintf(w, `{"host": "heracles", %s"markers": [{"group": "a", "present": true}, {"group": "c", "present": false}], "groups": [{"name": "c", "owner": "daedalus"}]}`, online)
	}))
	defer srv.Close()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}}}
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"heracles": {Tailnet: "100.64.0.2"}, "atlas": {Tailnet: "100.64.0.1"}}}
	l := askLater(context.Background(), m, c, "heracles", "c")
	if !l.Answers || l.Online == nil || *l.Online || l.Holds == nil || *l.Holds {
		t.Errorf("it answers, does not see the internet and does not hold group c: %+v", l)
	}
	if v, err := askView(context.Background(), m, c, "heracles", false); err != nil || v.Internet != nil {
		t.Errorf("a group with one backup asks nothing more than before: %+v %v", v, err)
	}
	if l.Abstains {
		t.Error("a build that does not say what it decides is taken to decide")
	}
	decides = `"decides": ["a"], `
	if l = askLater(context.Background(), m, c, "heracles", "c"); !l.Abstains {
		t.Errorf("it decides another group and not this one: %+v", l)
	}
	decides = `"decides": ["a", "c"], `
	if l = askLater(context.Background(), m, c, "heracles", "c"); l.Abstains {
		t.Errorf("it decides this one: %+v", l)
	}
	decides = ""
	old = true
	if l = askLater(context.Background(), m, c, "heracles", "c"); !l.Answers || l.Online != nil || l.Holds == nil {
		t.Errorf("an older build answers and does not say: %+v", l)
	}
	if l = askLater(context.Background(), m, c, "heracles", "x"); l.Holds != nil {
		t.Errorf("no word on a group is not known, not no: %+v", l)
	}
	if l = askLater(context.Background(), m, c, "atlas", "c"); l.Answers {
		t.Errorf("another host's answer is not this one's: %+v", l)
	}
	srv.Close()
	if l = askLater(context.Background(), m, c, "heracles", "c"); l.Answers {
		t.Errorf("silent: %+v", l)
	}
}

func TestThePlacementSaysWhetherTheHostSeesTheInternetOnlyWhenAsked(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	looks := 0
	s := &api.Server{Self: "heracles", Auth: phone{}, Placement: placementStatus(&placement.Keeper{Self: "heracles", Manifest: &manifest.Manifest{}, DB: db},
		func(context.Context) bool { looks++; return true })}
	for path, want := range map[string]bool{"/v1/placement": false, "/v1/placement?internet=1": true} {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"internet": true`) != want {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if looks != 1 {
		t.Errorf("it looks only when asked: %d looks", looks)
	}
}

// A copy that comes up while the home is cut off (an update in progress that ends, a reboot that starts what Docker keeps running) is stopped again, and
// started with the rest once the home is back.
func TestACopyThatComesUpWhileCutOffIsStoppedToo(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	memos := r.running[1]
	r.running = r.running[:1] // an update has memos stopped
	r.cut = true
	r.run(t, 3*time.Minute)
	r.running = []fence.Copy{memos}
	r.run(t, 15*time.Second)
	if len(r.running) != 0 || len(r.notified) != 1 {
		t.Fatalf("stopped too, the owner told once: %v %v", r.running, r.notified)
	}
	r.s.killed = func() bool { return true }
	r.running = []fence.Copy{memos}
	r.run(t, 30*time.Second)
	if len(r.running) != 1 {
		t.Error("with the kill switch set a person starts what they want")
	}
	r.running, r.cut, r.s.killed = nil, false, func() bool { return false }
	r.run(t, 15*time.Second)
	if len(r.running) != 2 {
		t.Errorf("both run again: %v", r.running)
	}
}

func TestAStopThatFailsHalfWayLosesNoCopy(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.cut = true
	r.s.stop = func(context.Context, []fence.Copy) error { // the first stops, the second does not
		r.running = r.running[len(r.running)-1:]
		return errors.New("memos does not stop")
	}
	r.run(t, 3*time.Minute)
	r.s.stop = func(context.Context, []fence.Copy) error { r.running = nil; return nil }
	r.run(t, 15*time.Second)
	if len(r.running) != 0 || len(r.notified) != 1 {
		t.Fatalf("the next look stops the rest: %v %v", r.running, r.notified)
	}
	r.cut = false
	r.run(t, 15*time.Second)
	if len(r.running) != 2 {
		t.Errorf("both run again, not only the last one stopped: %v", r.running)
	}
}

func TestAStopCutShortIsStartedAgain(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.cut = true
	r.s.stop = func(context.Context, []fence.Copy) error {
		r.running = r.running[1:]
		return errors.New("memos does not stop")
	}
	r.run(t, 2*time.Minute+15*time.Second) // one look that stops
	started := []fence.Copy{}
	r.s.start = func(_ context.Context, cs []fence.Copy) error { started = cs; return nil }
	r.cut = false
	r.run(t, 15*time.Second)
	if len(started) != 2 {
		t.Errorf("the home is back before every copy was stopped: all are started: %v", started)
	}
}

func TestALookCutShortByAStoppingDaemonSaysNothing(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.run(t, 30*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.cut = true // every question of a cancelled look fails
	r.s.check(ctx)
	if rec, _ := readSelfFence(r.s.file); !rec.State.IsolatedSince.IsZero() {
		t.Errorf("the home is not cut off, its daemon is stopping: %+v", rec)
	}
}

// Turned to dry-run or off while its copies are stopped, it still starts what it stopped, and stops nothing more.
func TestWhatWasStoppedIsStartedWhateverTheModeIsNow(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.cut = true
	r.run(t, 3*time.Minute)
	if got := selfFenceMode(selffence.ModeOff, r.s.file); got != selffence.ModeDryRun {
		t.Errorf("off with copies stopped: %q", got)
	}
	r.s.mode = selffence.ModeDryRun
	r.cut = false
	r.run(t, 15*time.Second)
	if len(r.running) != 2 {
		t.Errorf("they run again: %v", r.running)
	}
	if got := selfFenceMode(selffence.ModeOff, r.s.file); got != selffence.ModeOff {
		t.Errorf("off with nothing stopped: %q", got)
	}
}

func TestAStartThatKeepsFailingIsToldOnce(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.cut = true
	r.run(t, 3*time.Minute)
	start := r.s.start
	r.s.start = func(context.Context, []fence.Copy) error { return errors.New("no such image") }
	r.cut, r.notified, r.events = false, nil, nil
	r.run(t, 2*time.Minute)
	if len(r.notified) != 1 || len(r.events) != 1 || !strings.Contains(r.notified[0], "could not start") {
		t.Errorf("told once: %v %v", r.notified, r.events)
	}
	r.s.start = start
	r.run(t, 15*time.Second)
	if len(r.running) != 2 {
		t.Errorf("and tried until it works: %v", r.running)
	}
}

func TestWithNoCopyRunningTheOwnerIsNotTold(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.running, r.cut = nil, true
	r.run(t, 3*time.Minute)
	r.cut = false
	r.run(t, 30*time.Second)
	if len(r.notified) != 0 || len(r.running) != 0 {
		t.Errorf("copies someone had stopped before stay stopped, and nothing is said: %v %v", r.running, r.notified)
	}
}

func TestTheHomeHasItsDataBackOnlyOnceThisPromotionsReceiveIsDone(t *testing.T) {
	ctx := context.Background()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t0 := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	plan := func(id, status string, at time.Time) {
		if err := db.CreatePlan(ctx, state.Plan{ID: id, Group: "a", Kind: "receive", Created: at}); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdatePlan(ctx, id, 0, status, "", at); err != nil {
			t.Fatal(err)
		}
	}
	place := func(owner string, at time.Time) {
		if err := db.SetPlacement(ctx, state.Placement{Group: "a", Owner: owner, Epoch: 2, Since: at}); err != nil {
			t.Fatal(err)
		}
	}
	plan("old", state.PlanDone, t0.Add(-time.Hour))
	place("heracles", t0)
	if receivedBack(ctx, db, "a", "atlas") {
		t.Error("an earlier promotion's receive")
	}
	plan("failed", state.PlanFailed, t0.Add(time.Minute))
	if receivedBack(ctx, db, "a", "atlas") {
		t.Error("a receive that failed")
	}
	plan("done", state.PlanDone, t0.Add(2*time.Minute))
	if !receivedBack(ctx, db, "a", "atlas") {
		t.Error("this promotion's receive is done")
	}
	place("atlas", t0.Add(3*time.Minute))
	if receivedBack(ctx, db, "a", "atlas") {
		t.Error("the group is at home: nothing to tell")
	}
}

// Copies that nothing will start again are never let go of in silence: neither those of a group that is at home and moved meanwhile, nor those a home
// leaves stopped because it cannot tell.
func TestCopiesThatStayStoppedAreTold(t *testing.T) {
	r := newSelfFenceRig(t, selffence.ModeOn)
	r.decider = &selffence.Placement{Host: "heracles", Owner: "atlas", Epoch: 3, Age: 24 * time.Hour}
	r.run(t, time.Minute)
	r.cut = true
	r.run(t, 3*time.Minute)
	r.cut, r.decider = false, &selffence.Placement{Host: "heracles", Owner: "atlas", Epoch: 5, Age: time.Minute}
	r.run(t, time.Minute)
	if len(r.running) != 0 || len(r.notified) != 2 || r.notified[1] != "atlas's copies of group a stay stopped" {
		t.Errorf("moved and back: %v %v", r.running, r.notified)
	}

	r = newSelfFenceRig(t, selffence.ModeOn)
	r.cut = true
	r.run(t, 3*time.Minute)
	r.cut, r.decider = false, nil // the internet is back, and neither the decider nor Cloudflare says anything
	r.run(t, 9*time.Minute)
	if len(r.notified) != 1 {
		t.Errorf("not at once: %v", r.notified)
	}
	r.run(t, 30*time.Minute)
	if len(r.running) != 0 || len(r.notified) != 2 || r.notified[1] != "atlas's copies of group a stay stopped" {
		t.Errorf("told once: %v %v", r.running, r.notified)
	}
}

func TestSelfFenceLookGathersFactsFromLoopbackListeners(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := manifest.Parse(strings.NewReader(`version: 1
hosts:
  prometheus: {tailnet: 100.64.0.3, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
failover_groups:
  c: {home: prometheus, backups: [heracles, atlas], marker: docker/failover/PROMOTED-C}
services:
  gitea: {compose: docker/gitea, home: prometheus, fallbacks: [heracles, atlas], failover: c}
`))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	now := time.Now().UTC()
	deciderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := placement.View{
			Host:    "heracles",
			TakenAt: now,
			Decides: []string{"c"},
			Markers: []placement.GroupMarker{{Group: "c", Present: false}},
			Groups:  []placement.Group{{Name: "c", Owner: "prometheus", Epoch: 1, Since: now.Add(-time.Hour)}},
		}
		if r.URL.Query().Get("internet") == "1" {
			b := true
			v.Internet = &b
		}
		_ = json.NewEncoder(w).Encode(v)
	}))
	defer deciderSrv.Close()

	laterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := false
		v := placement.View{
			Host:     "atlas",
			TakenAt:  now,
			Internet: &b,
			Decides:  []string{"other"},
			Markers:  []placement.GroupMarker{{Group: "c", Present: false}},
		}
		_ = json.NewEncoder(w).Encode(v)
	}))
	defer laterSrv.Close()

	oldTargets, oldBase := internetTargets, peerBase
	internetTargets = []string{ln.Addr().String()}
	peerBase = func(h manifest.Host) string {
		if h.Tailnet == "100.64.0.2" {
			return deciderSrv.URL
		}
		return laterSrv.URL
	}
	defer func() { internetTargets, peerBase = oldTargets, oldBase }()

	look := selfFenceLook(m, "c", home)
	f := look(context.Background(), false)
	if !f.Internet || !f.Decider || f.DeciderOnline == nil || !*f.DeciderOnline || f.DeciderAbstains {
		t.Fatalf("unexpected facts: %+v", f)
	}
	if f.Placement == nil || f.Placement.Owner != "prometheus" || f.Placement.Marker {
		t.Errorf("unexpected placement: %+v", f.Placement)
	}
	if len(f.Later) != 1 || !f.Later[0].Answers || f.Later[0].Online == nil || *f.Later[0].Online || !f.Later[0].Abstains {
		t.Errorf("unexpected later: %+v", f.Later)
	}

	// Closed internet listener and closed decider server: both report false.
	ln.Close()
	deciderSrv.Close()
	f2 := look(context.Background(), false)
	if f2.Internet || f2.Decider {
		t.Errorf("expected offline and unreachable decider, got: %+v", f2)
	}
}

func TestSelfFenceStartStartsOnlyStoppedCopiesWhenGroupHasNotMoved(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir)
	logFile := filepath.Join(t.TempDir(), "docker.log")
	writeFakeDocker(t, binDir, logFile)
	for _, d := range []string{"docker/gitea", "docker/caddy"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	m, err := manifest.Parse(strings.NewReader(`version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles], self_fence: on}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  caddy: {compose: docker/caddy, home: atlas}
`))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}

	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	docker := fakeContainers{cts: []dockeract.Container{
		labelled("gitea", "running", filepath.Join(home, "docker/gitea"), "gitea"),
		labelled("caddy", "running", filepath.Join(home, "docker/caddy"), "caddy"),
	}}

	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	cut := false
	owner := "atlas"
	marker := false
	sf := selfFencerFor(m, "a", "atlas", home, db, docker, nil)
	if err := os.MkdirAll(filepath.Dir(sf.file), 0o755); err != nil {
		t.Fatal(err)
	}
	sf.after = 2 * time.Minute
	sf.look = func(context.Context, bool) selffence.Facts {
		if cut {
			return selffence.Facts{Now: now}
		}
		return selffence.Facts{
			Now:       now,
			Internet:  true,
			Decider:   true,
			Placement: &selffence.Placement{Owner: owner, Marker: marker, Since: now.Add(-time.Hour), Age: time.Hour},
		}
	}

	// Cut off: stops only group a's gitea, not caddy.
	cut = true
	for end := now.Add(3 * time.Minute); now.Before(end); now = now.Add(15 * time.Second) {
		if _, err := sf.check(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	wantStop := filepath.Join(home, "docker/gitea") + "|compose stop gitea"
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 0 || lines[0] != wantStop || strings.Contains(string(b), "caddy") {
		t.Fatalf("cut off stop:\ngot:\n%s\nwant only %q", string(b), wantStop)
	}

	// Reconnected, but group moved to heracles: start must NOT happen.
	_ = os.WriteFile(logFile, nil, 0o644)
	cut, owner, marker = false, "heracles", true
	now = now.Add(15 * time.Second)
	if _, err := sf.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(logFile); len(b) != 0 {
		t.Errorf("moved group must not start copies, got: %s", string(b))
	}

	// Reset and cut off again, then reconnect with group still at atlas: selfFenceStart runs.
	_ = os.Remove(sf.file)
	_ = os.WriteFile(logFile, nil, 0o644)
	sf = selfFencerFor(m, "a", "atlas", home, db, docker, nil)
	sf.after = 2 * time.Minute
	sf.look = func(context.Context, bool) selffence.Facts {
		if cut {
			return selffence.Facts{Now: now}
		}
		return selffence.Facts{
			Now:       now,
			Internet:  true,
			Decider:   true,
			Placement: &selffence.Placement{Owner: "atlas", Marker: false, Since: now.Add(-time.Hour), Age: time.Hour},
		}
	}
	cut = true
	for end := now.Add(3 * time.Minute); now.Before(end); now = now.Add(15 * time.Second) {
		if _, err := sf.check(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(logFile, nil, 0o644)
	cut = false
	now = now.Add(15 * time.Second)
	if _, err := sf.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantStart := filepath.Join(home, "docker/gitea") + "|compose up -d gitea\n"
	if b, _ := os.ReadFile(logFile); string(b) != wantStart {
		t.Errorf("unmoved group start:\ngot:\n%s\nwant:\n%s", string(b), wantStart)
	}
}
