// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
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
	reachers  []string // witnesses that reach heracles
	internet  bool
	mu        sync.Mutex // the API and ping are asked at once
	asked     []string
}

func (f *fakeProbes) ask(q string) { f.mu.Lock(); f.asked = append(f.asked, q); f.mu.Unlock() }

func (f *fakeProbes) probes() tierProbes {
	return tierProbes{
		API:      func(_ context.Context, h string) bool { f.ask("api " + h); return f.api },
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
	atlas := tierFor(m, "c", "atlas", filepath.Join(t.TempDir(), "none"), db, f.probes())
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
	heracles := tierFor(m, "c", "heracles", hmarker, db, f.probes())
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
	if askOnlyFor(m, "c", "heracles", db, time.Now) != nil {
		t.Fatal("the first decider has no such rule")
	}
	down := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	ask := askOnlyFor(m, "c", "atlas", db, func() time.Time { return down })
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
