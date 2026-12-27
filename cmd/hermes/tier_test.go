// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/approval"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/placement"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// group C with a second backup (docs/rollout/second-backup.md): home prometheus, heracles (the witness, the first decider), then atlas; hestia a witness host.
const tierManifest = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: docker/standby/PROMOTED}
  prometheus: {tailnet: 100.64.0.3, public: 192.0.2.3, role: worker}
  hestia: {tailnet: 100.64.0.9, role: worker}
failover_groups:
  c: {home: prometheus, backups: [heracles, atlas], marker: docker/failover/PROMOTED-C, check: {url: "https://git.example.dev/"}, receive: {},
      failback: {verify: [{url: "https://git.example.dev/"}]}}
services:
  gitea: {compose: docker/gitea, home: prometheus, fallbacks: [heracles, atlas], failover: c}
dns:
  targets: [{name: edge3.example.dev, group: c}]
  default: edge3.example.dev
`

func tierRig(t *testing.T) (*manifest.Manifest, *state.DB) {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(tierManifest))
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
	t.Cleanup(func() { db.Close() })
	return m, db
}

// fakeProbes: heracles answers on whichever of the API, ping and witnesses are listed; asked records what was asked.
type fakeProbes struct {
	api, ping bool
	decides   failover.Decides
	reachers  []string                 // witnesses that reach heracles
	heard     map[string]time.Duration // how long ago each witness that answers heard heracles's Hermes
	moved     bool                     // the group's target no longer points at the home
	internet  bool
	mu        sync.Mutex // the API and ping are asked at once
	asked     []string
}

func (f *fakeProbes) ask(q string) { f.mu.Lock(); f.asked = append(f.asked, q); f.mu.Unlock() }

func (f *fakeProbes) probes() tierProbes {
	return tierProbes{
		API:      func(_ context.Context, h string) (bool, failover.Decides) { f.ask("api " + h); return f.api, f.decides },
		Heard:    func(_ context.Context, w, h string) (time.Duration, bool) { d, ok := f.heard[w]; return d, ok },
		Home:     func(context.Context) bool { return !f.moved },
		Ping:     func(_ context.Context, h string) bool { f.ask("ping " + h); return f.ping },
		Reach:    func(_ context.Context, w, h string) bool { return slices.Contains(f.reachers, w) },
		Internet: func(context.Context) bool { return f.internet },
	}
}

func TestTheGateAsEachDeciderSeesIt(t *testing.T) {
	m, db := tierRig(t)
	ctx := context.Background()
	db.SetPlacement(ctx, state.Placement{Group: "c", Owner: "prometheus", Epoch: 1, Since: time.Now()})
	f := &fakeProbes{internet: true}
	atlas, _ := tierFor(m, "c", "atlas", filepath.Join(t.TempDir(), "none"), db, f.probes(), time.Now)
	for name, c := range map[string]struct {
		api, ping bool
		reachers  []string
		held      bool
		why       string
	}{
		"heracles's Hermes answers":  {api: true, held: true, why: "heracles can act"},
		"only its ping answers":      {ping: true, held: true, why: "heracles can act"},
		"only a witness reaches it":  {reachers: []string{"hestia"}, held: true, why: "heracles can act"},
		"the home's word is no sign": {reachers: []string{"prometheus"}, held: false},
		"all three say no":           {held: false},
	} {
		f.api, f.ping, f.reachers = c.api, c.ping, c.reachers
		held, _, why := atlas(ctx, failover.State{}, false)
		if held != c.held || !strings.Contains(why, c.why) {
			t.Errorf("%s: held %v (%s)", name, held, why)
		}
	}
	f.api, f.ping, f.reachers, f.internet = false, false, nil, false
	if held, _, why := atlas(ctx, failover.State{}, false); !held || !strings.Contains(why, "cut off from the internet") {
		t.Errorf("atlas cut off itself: %v %s", held, why)
	}

	// heracles, the first, never asks about anyone; it is held only by another backup holding the group
	hmarker := filepath.Join(t.TempDir(), "PROMOTED-C")
	f.asked = nil
	heracles, _ := tierFor(m, "c", "heracles", hmarker, db, f.probes(), time.Now)
	if held, _, _ := heracles(ctx, failover.State{}, false); held || len(f.asked) != 0 {
		t.Errorf("the first decider: held %v, asked %v", held, f.asked)
	}
	db.SetPlacement(ctx, state.Placement{Group: "c", Owner: "atlas", Epoch: 2, Since: time.Now()})
	if held, _, why := heracles(ctx, failover.State{}, false); !held || why != "atlas holds the group" {
		t.Errorf("atlas holds the group: heracles is held: %v %s", held, why)
	}
	// atlas holds it: it decides its own failback, and asks nothing about heracles to do so
	f.api, f.asked = true, nil
	if held, _, _ := atlas(ctx, failover.State{Promoted: true}, false); held || len(f.asked) != 0 {
		t.Errorf("atlas's failback is its own: held %v, asked %v", held, f.asked)
	}
	// heracles's own promotion superseded by atlas's (D3): held, even with a state that says it holds the group
	os.WriteFile(hmarker, []byte("2026-10-26T01:00:00Z\nsuperseded by atlas at 2026-10-26T01:30:00Z\n"), 0o644)
	if held, _, why := heracles(ctx, failover.State{Promoted: true}, false); !held || !strings.Contains(why, "superseded by atlas's") {
		t.Errorf("superseded: %v %s", held, why)
	}
	os.Remove(hmarker)
	// a drill on atlas takes heracles as unable to act
	db.SetPlacement(ctx, state.Placement{Group: "c", Owner: "prometheus", Epoch: 3, Since: time.Now()})
	if held, _, _ := atlas(ctx, failover.State{}, true); held {
		t.Error("a drill on the second decider is not held by the first")
	}
}

// D2: the copy's lag is when the home went down less the oldest of each subject's last install before it.
func TestACopysLagFromTheReplicasInstalls(t *testing.T) {
	m, db := tierRig(t)
	ctx := context.Background()
	if askOnlyFor(m, "c", "heracles", db, nil, time.Now) != nil {
		t.Fatal("the first decider has no such rule")
	}
	down := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	ask := askOnlyFor(m, "c", "atlas", db, func() string { return "" }, func() time.Time { return down })
	st := failover.State{DownSince: down}
	if got := ask(ctx, st); !strings.Contains(got, "no install of gitea's copy is recorded here") {
		t.Errorf("nothing installed: %q", got)
	}
	run := func(subject, verdict string, ago time.Duration) {
		if _, err := db.RecordReplicaRun(ctx, state.ReplicaRun{Service: "gitea", Subject: subject, Kind: "sqlite", Started: down.Add(-ago), Finished: down.Add(-ago), Verdict: verdict}); err != nil {
			t.Fatal(err)
		}
	}
	run("gitea.db", state.VerdictInstalled, 8*time.Minute)
	run("data/", state.VerdictInstalled, 50*time.Minute)
	run("data/", state.VerdictError, 5*time.Minute) // a failed run is no install
	if got := ask(ctx, st); got != "its copy is 50 min behind" {
		t.Errorf("the oldest subject's last install: %q", got)
	}
	run("data/", state.VerdictInstalled, 9*time.Minute)
	if got := ask(ctx, st); got != "" {
		t.Errorf("current: %q", got)
	}
	run("data/", state.VerdictError, 0)
	run("blobs/", state.VerdictError, 20*time.Minute)
	if got := ask(ctx, st); !strings.Contains(got, "(blobs/) is recorded here") {
		t.Errorf("a subject never installed: %q", got)
	}
	// an install after the home went down does not count for it (it cannot be of the home's last data)
	run("blobs/", state.VerdictInstalled, -5*time.Minute)
	if got := ask(ctx, st); !strings.Contains(got, "(blobs/)") {
		t.Errorf("an install after the outage began: %q", got)
	}
	// a declared part with no record at all in replica_runs still triggers ask-only
	run("blobs/", state.VerdictInstalled, time.Minute)
	s := m.Services["gitea"]
	s.Data = []manifest.Data{
		{Path: "docker/gitea/data/gitea/gitea.db", Kind: manifest.KindSQLite},
		{Path: "docker/gitea/data", Kind: manifest.KindFiles, Exclude: []string{"gitea/gitea.db*"}},
		{Path: "docker/gitea/data/extra.db", Kind: manifest.KindSQLite},
	}
	s.Replica = &manifest.Replica{Install: true, TaskConfig: manifest.TaskConfig{Mode: manifest.ModeOn, Schedule: "every 10m"}}
	m.Services["gitea"] = s
	if got := ask(ctx, st); !strings.Contains(got, "(extra.db)") {
		t.Errorf("a declared part with no record at all: %q", got)
	}
}

// Each decider that is a backup runs a live decider, and a press for its request is recorded there; takeover is accepted on atlas.
func TestASecondDecidersRunnerButtonsAndTakeover(t *testing.T) {
	m, db := tierRig(t)
	if !slices.Equal(liveGroups(m, "atlas"), []string{"c"}) || !slices.Equal(liveGroups(m, "heracles"), []string{"c"}) || len(liveGroups(m, "hestia")) != 0 {
		t.Errorf("live groups: atlas %v, heracles %v, hestia %v", liveGroups(m, "atlas"), liveGroups(m, "heracles"), liveGroups(m, "hestia"))
	}
	answer := approval.Answer(m, "atlas", db, time.Now)
	tok := notify.ActionToken{Args: map[string]string{"group": "c", "request": "r1", "verb": "allow"}}
	if _, err := answer(context.Background(), tok, "owner"); err != nil {
		t.Errorf("a press for atlas's request, on atlas: %v", err)
	}
	if _, err := approval.Answer(m, "hestia", db, time.Now)(context.Background(), tok, "owner"); err == nil {
		t.Error("a host that decides nothing refuses it")
	}
	if _, err := handoverFor(m, "c", "atlas", t.TempDir(), db); err != nil {
		t.Errorf("atlas may take group c over: %v", err)
	}
	if _, err := handoverFor(m, "c", "hestia", t.TempDir(), db); err == nil || !strings.Contains(err.Error(), "decided by [heracles atlas]") {
		t.Errorf("hestia: %v", err)
	}
}

// A first decider that is up and does not decide, or whose Hermes is silent while the machine answers, does not keep the next one from the group.
func TestAFirstDeciderThatIsUpAndDoesNotDecide(t *testing.T) {
	m, db := tierRig(t)
	ctx := context.Background()
	db.SetPlacement(ctx, state.Placement{Group: "c", Owner: "prometheus", Epoch: 1, Since: time.Now()})
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	f := &fakeProbes{internet: true, api: true, ping: true, reachers: []string{"hestia"}, decides: failover.DecidesNo}
	atlas, silent := tierFor(m, "c", "atlas", filepath.Join(t.TempDir(), "none"), db, f.probes(), func() time.Time { return now })
	look := func(after time.Duration) (bool, string) {
		t.Helper()
		now = now.Add(after)
		held, _, why := atlas(ctx, failover.State{}, false)
		return held, why + silent()
	}
	if held, why := look(0); held || why != "" {
		t.Errorf("heracles says that it does not decide: atlas does, on its own: %v %q", held, why)
	}
	f.decides = failover.DecidesYes
	if held, _ := look(time.Minute); !held {
		t.Error("heracles decides again: atlas is held")
	}
	f.decides = failover.DecidesUnsaid
	if held, _ := look(time.Minute); !held {
		t.Error("a Hermes that does not say is taken to decide")
	}
	// its Hermes goes silent while the machine answers
	f.api, f.heard = false, map[string]time.Duration{"hestia": 11 * time.Minute}
	if held, _ := look(time.Minute); !held {
		t.Error("silent just now: held")
	}
	if held, _ := look(9 * time.Minute); !held {
		t.Error("silent for 9 minutes: held")
	}
	if held, why := look(time.Minute); held || !strings.Contains(why, "its Hermes has not answered for 10 min") {
		t.Errorf("silent for 10 minutes: atlas asks, and says why it does not act on its own: %v %q", held, why)
	}
	if why := askOnlyFor(m, "c", "atlas", db, silent, time.Now)(ctx, failover.State{}); !strings.Contains(why, "heracles is up") {
		t.Errorf("a person's to allow: %q", why)
	}
	for name, sign := range map[string]func(*fakeProbes){
		"hestia still hears it":         func(f *fakeProbes) { f.heard = map[string]time.Duration{"hestia": time.Minute} },
		"no other host answers":         func(f *fakeProbes) { f.heard = nil },
		"the group's target has moved":  func(f *fakeProbes) { f.moved = true },
		"only a witness reaches it now": func(f *fakeProbes) { f.ping = false },
	} {
		was, moved, ping := f.heard, f.moved, f.ping
		sign(f)
		if held, why := look(time.Minute); !held || !strings.Contains(why, "heracles can act") {
			t.Errorf("%s: %v %q", name, held, why)
		}
		f.heard, f.moved, f.ping = was, moved, ping
	}
	// an answer in between starts the ten minutes over
	f.api = true
	look(time.Minute)
	f.api = false
	if held, _ := look(time.Minute); !held {
		t.Error("it answered a minute ago: held")
	}
}

// What a decider's answer says, from this build and from one before it.
func TestWhatADecidersHermesAnswers(t *testing.T) {
	m, _ := tierRig(t)
	answer, code := "", http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code); fmt.Fprint(w, answer) }))
	defer srv.Close()
	old := peerBase
	peerBase = func(manifest.Host) string { return srv.URL }
	defer func() { peerBase = old }()
	for name, c := range map[string]struct {
		answer string
		code   int
		want   failover.Decides
	}{
		"it decides c":                  {`{"host":"heracles","decides":["a","c"]}`, 200, failover.DecidesYes},
		"it decides another group":      {`{"host":"heracles","decides":["a"]}`, 200, failover.DecidesNo},
		"it decides nothing":            {`{"host":"heracles","decides":[]}`, 200, failover.DecidesNo},
		"it cannot tell":                {`{"host":"heracles","decides":null}`, 200, failover.DecidesUnsaid},
		"a build from before":           {`{"host":"heracles","markers":[{"group":"c"}],"groups":[]}`, 200, failover.DecidesUnsaid},
		"another host":                  {`{"host":"atlas","decides":[]}`, 200, failover.DecidesUnsaid},
		"an error, from a Hermes there": {`no`, 500, failover.DecidesUnsaid},
	} {
		answer, code = c.answer, c.code
		if ok, d := askDecides(context.Background(), m, srv.Client(), "heracles", "c"); !ok || d != c.want {
			t.Errorf("%s: %v %v", name, ok, d)
		}
	}
	srv.Close()
	if ok, d := askDecides(context.Background(), m, http.DefaultClient, "heracles", "c"); ok || d != failover.DecidesUnsaid {
		t.Errorf("no answer: %v %v", ok, d)
	}
}

// A host says that it decides a group only when it is taken over there and its decider ends its runs, or carries out a plan; /problems of the first
// decider says when it does not.
func TestAHostSaysWhichGroupsItDecides(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	m, db := tierRig(t)
	ctx := context.Background()
	now := time.Now()
	lines := func(self string, up time.Duration) string {
		return strings.Join(deciderProblems(m, self, db, now.Add(-up), func() time.Time { return now })(ctx), "\n")
	}
	want := func(what string, groups ...string) {
		t.Helper()
		if got, err := decidedHere(ctx, m, "heracles", db, now); err != nil || !slices.Equal(got, groups) {
			t.Errorf("%s: %v %v", what, got, err)
		}
	}
	want("not taken over")
	if got := lines("heracles", time.Minute); !strings.Contains(got, "failover c is not taken over") || !strings.Contains(got, "hermes failover takeover c") {
		t.Errorf("the first decider says so: %q", got)
	}
	if got := lines("atlas", time.Hour) + lines("hestia", time.Hour); got != "" {
		t.Errorf("a later decider, or none, does not: %q", got)
	}
	file := failover.TakeoverPath(dataDir(), "c")
	if err := failover.WriteTakeover(file, failover.Takeover{Since: now.Add(-time.Hour), By: "test"}); err != nil {
		t.Fatal(err)
	}
	want("taken over, and no run has ended")
	if got := lines("heracles", time.Minute); got != "" {
		t.Errorf("Hermes has just started: %q", got)
	}
	if got := lines("heracles", 10*time.Minute); !strings.Contains(got, "failover c has no decider running here") {
		t.Errorf("and it stays so: %q", got)
	}
	db.SaveShadow(ctx, failover.LiveStateKey("c"), []byte("{}"), now.Add(-time.Minute))
	want("it runs", "c")
	if got := lines("heracles", time.Hour); got != "" {
		t.Errorf("nothing to say: %q", got)
	}
	db.SaveShadow(ctx, failover.LiveStateKey("c"), []byte("{}"), now.Add(-10*time.Minute))
	want("its last run ended ten minutes ago")
	db.CreatePlan(ctx, state.Plan{ID: "c-promote-1", Group: "c", Kind: "promote", Created: now.Add(-9 * time.Minute)})
	want("that run carries out a plan", "c")
	os.WriteFile(file, []byte("{"), 0o600)
	if _, err := decidedHere(ctx, m, "heracles", db, now); err == nil {
		t.Error("a takeover file that cannot be read is not none")
	}
	if got := lines("heracles", time.Hour); !strings.HasPrefix(got, "failover c ") || !strings.Contains(got, "cannot be read") {
		t.Errorf("%q", got)
	}
}

func TestLiveTierProbesJudgesAnsweringRefusedAndTimedOutConnections(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir)
	tsFlag := filepath.Join(t.TempDir(), "ts-fail")
	tsScript := `#!/bin/sh
if [ -f "` + tsFlag + `" ]; then
  exit 1
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "tailscale"), []byte(tsScript), 0o755); err != nil {
		t.Fatal(err)
	}

	m, _ := tierRig(t)
	// Clear DNS so liveTierProbes.Internet uses anyAnswers(internetTargets) and Home returns false.
	m.DNS = nil

	now := time.Now().UTC()
	var block bool
	reachable := true
	unblock := make(chan struct{})
	defer close(unblock)

	handler := func(host string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if block {
				select {
				case <-r.Context().Done():
				case <-unblock:
				}
				return
			}
			switch r.URL.Path {
			case "/v1/placement":
				_ = json.NewEncoder(w).Encode(placement.View{
					Host:    host,
					TakenAt: now,
					Decides: []string{"c"},
					Groups: []placement.Group{{
						Name:  "c",
						Words: []placement.Word{{Host: "heracles", Heard: now.Add(-2 * time.Minute)}},
					}},
				})
			case "/v1/reach":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"host":      host,
					"target":    "heracles",
					"reachable": reachable,
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}
	}
	srv := httptest.NewServer(handler("heracles"))
	defer srv.Close()
	hestiaSrv := httptest.NewServer(handler("hestia"))
	defer hestiaSrv.Close()

	oldBase := peerBase
	peerBase = func(h manifest.Host) string {
		if h.Tailnet == "100.64.0.9" {
			return hestiaSrv.URL
		}
		return srv.URL
	}
	defer func() { peerBase = oldBase }()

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
	oldTargets := internetTargets
	internetTargets = []string{ln.Addr().String()}
	defer func() { internetTargets = oldTargets }()

	p := liveTierProbes(m, "c", home)
	ctx := context.Background()

	// Answering connections.
	if ok, dec := p.API(ctx, "heracles"); !ok || dec != failover.DecidesYes {
		t.Errorf("API answering: %v %v", ok, dec)
	}
	if ago, ok := p.Heard(ctx, "hestia", "heracles"); !ok || ago != 2*time.Minute {
		t.Errorf("Heard answering: %v %v", ago, ok)
	}
	if !p.Reach(ctx, "hestia", "heracles") {
		t.Error("Reach answering: expected true")
	}
	reachable = false
	if p.Reach(ctx, "hestia", "heracles") {
		t.Error("Reach with a witness that cannot reach the host: expected false")
	}
	if !p.Ping(ctx, "heracles") {
		t.Error("Ping succeeding: expected true")
	}
	if !p.Internet(ctx) {
		t.Error("Internet accepting: expected true")
	}
	if p.Home(ctx) {
		t.Error("Home with no DNS target: expected false")
	}

	// Timed-out connections.
	block = true
	toCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if ok, dec := p.API(toCtx, "heracles"); ok || dec != failover.DecidesUnsaid {
		t.Errorf("API timed out: %v %v", ok, dec)
	}
	if _, ok := p.Heard(toCtx, "hestia", "heracles"); ok {
		t.Error("Heard timed out: expected false")
	}
	if p.Reach(toCtx, "hestia", "heracles") {
		t.Error("Reach timed out: expected false")
	}
	if err := os.WriteFile(tsFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p.Ping(ctx, "heracles") {
		t.Error("Ping failing: expected false")
	}
	if p.Internet(toCtx) {
		t.Error("Internet with expired context: expected false")
	}

	// Refused connections.
	srv.Close()
	hestiaSrv.Close()
	ln.Close()
	if ok, dec := p.API(ctx, "heracles"); ok || dec != failover.DecidesUnsaid {
		t.Errorf("API refused: %v %v", ok, dec)
	}
	if _, ok := p.Heard(ctx, "hestia", "heracles"); ok {
		t.Error("Heard refused: expected false")
	}
	if p.Reach(ctx, "hestia", "heracles") {
		t.Error("Reach refused: expected false")
	}
	if p.Internet(ctx) {
		t.Error("Internet refused: expected false")
	}
}
