// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type handoverRig struct {
	h   *Handover
	dir string
	obs Obs
}

func newHandoverRig(t *testing.T) *handoverRig {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 10, 22, 12, 30, 0, 0, time.UTC)
	r := &handoverRig{dir: dir, obs: Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}}
	data := t.TempDir()
	r.h = &Handover{Group: "b", Marker: filepath.Join(dir, "PROMOTED-REV"), File: TakeoverPath(data, "b"), ReadyFile: ReadyPath(data, "b"), By: "test", DB: db,
		Observe:    func(context.Context) Obs { return r.obs },
		PlansBuild: func() error { return nil },
		Now:        func() time.Time { return now }}
	if err := os.WriteFile(r.h.ReadyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(r.h.ReadyFile, now, now)
	return r
}

func (r *handoverRig) touch(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func refused(t *testing.T, err error, want string) {
	t.Helper()
	var ref *Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), want) {
		t.Fatalf("want a refusal mentioning %q, got %v", want, err)
	}
}

func TestATakeoverSwitchesHermesOn(t *testing.T) {
	r := newHandoverRig(t)
	if err := r.h.Takeover(context.Background()); err != nil {
		t.Fatal(err)
	}
	tk, on, err := ReadTakeover(r.h.File)
	if err != nil || !on || tk.By != "test" {
		t.Fatalf("the takeover file: %+v %v %v", tk, on, err)
	}
	evs, _ := r.h.DB.FailoverEvents(context.Background(), "b", time.Time{}, 0)
	if len(evs) != 1 || evs[0].Kind != "takeover" || !strings.Contains(evs[0].Detail, "Hermes decides group b") {
		t.Errorf("an event says so: %+v", evs)
	}
	refused(t, r.h.Takeover(context.Background()), "already taken over")
}

func TestATakeoverRefusesUntilHermesCanDecideAndChangesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(t *testing.T, r *handoverRig)
		want  string
	}{
		"promoted":               {func(t *testing.T, r *handoverRig) { r.touch(t, "PROMOTED-REV") }, "the promoted marker is set"},
		"the home is down":       {func(t *testing.T, r *handoverRig) { r.obs = Obs{HTTP: Down, Tailscale: Up, Pool: PoolHealthy} }, "not healthy"},
		"the pool is unknown":    {func(t *testing.T, r *handoverRig) { r.obs.Pool = PoolUnknown }, "not healthy"},
		"the kill switch":        {func(t *testing.T, r *handoverRig) { r.h.Killed = func() bool { return true } }, "kill switch"},
		"a plan cannot be built": {func(t *testing.T, r *handoverRig) { r.h.PlansBuild = func() error { return errors.New("no room") } }, "no room"},
		"no live decider":        {func(t *testing.T, r *handoverRig) { os.Remove(r.h.ReadyFile) }, "not running here"},
		"a stale live decider": {func(t *testing.T, r *handoverRig) {
			old := r.h.now().Add(-time.Hour)
			os.Chtimes(r.h.ReadyFile, old, old)
		}, "not running here"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newHandoverRig(t)
			c.setup(t, r)
			refused(t, r.h.Takeover(context.Background()), c.want)
			if _, on, _ := ReadTakeover(r.h.File); on {
				t.Error("no takeover file")
			}
		})
	}
}

func (r *handoverRig) liveState(t *testing.T, st State) {
	t.Helper()
	b, _ := json.Marshal(st)
	if err := r.h.DB.SaveShadow(context.Background(), LiveStateKey("b"), b, r.h.now()); err != nil {
		t.Fatal(err)
	}
}

func (r *handoverRig) plan(t *testing.T, status string) {
	t.Helper()
	p := state.Plan{ID: "b-promote-1", Group: "b", Kind: "promote", Created: r.h.now()}
	if err := r.h.DB.CreatePlan(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if status != state.PlanRunning {
		if err := r.h.DB.UpdatePlan(context.Background(), p.ID, 0, status, "x", r.h.now()); err != nil {
			t.Fatal(err)
		}
	}
}

// OpenProblems are what keep a group from being idle for Hermes: a drill and a sync of the standby need none.
func TestTheOpenProblemsOfAGroup(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(t *testing.T, r *handoverRig)
		want  string
	}{
		"promoted": {func(t *testing.T, r *handoverRig) { r.liveState(t, State{Promoted: true}) }, "is promoted"},
		"a request is open": {func(t *testing.T, r *handoverRig) {
			r.liveState(t, State{Promote: &Request{ID: "x"}})
		}, "a request is open"},
		"the home is down":  {func(t *testing.T, r *handoverRig) { r.liveState(t, State{DownSince: r.h.now()}) }, "is down"},
		"a plan is running": {func(t *testing.T, r *handoverRig) { r.plan(t, state.PlanRunning) }, "is running"},
		"a plan failed":     {func(t *testing.T, r *handoverRig) { r.plan(t, state.PlanFailed) }, "needs a person"},
		"the marker is set": {func(t *testing.T, r *handoverRig) { r.touch(t, "PROMOTED-REV") }, "marker is set"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newHandoverRig(t)
			if p := r.h.OpenProblems(context.Background()); len(p) != 0 {
				t.Fatalf("idle: %v", p)
			}
			c.setup(t, r)
			if p := strings.Join(r.h.OpenProblems(context.Background()), "; "); !strings.Contains(p, c.want) {
				t.Errorf("want %q among %q", c.want, p)
			}
		})
	}
}

func TestATakeoverIsRefusedWhileTheStandbyIsNotReady(t *testing.T) {
	r := newHandoverRig(t)
	r.h.Standby = func(context.Context) ([]string, error) {
		return []string{"gitea: network: external network hooks_net does not exist on heracles", "kutt/server: build: the image kutt-server:latest is neither on heracles nor buildable there"}, nil
	}
	err := r.h.Takeover(context.Background())
	refused(t, err, "the standby is not ready: gitea: network: external network hooks_net")
	if !strings.Contains(err.Error(), "kutt/server: build") {
		t.Errorf("every failing service is named: %v", err)
	}
	r.h.Standby = func(context.Context) ([]string, error) { return nil, errors.New("docker is not answering") }
	refused(t, r.h.Takeover(context.Background()), "readiness check could not run")
	r.h.Standby = func(context.Context) ([]string, error) { return nil, nil }
	if err := r.h.Takeover(context.Background()); err != nil {
		t.Errorf("a ready standby: %v", err)
	}
}

func (r *handoverRig) takenOver(t *testing.T) {
	t.Helper()
	if err := WriteTakeover(r.h.File, Takeover{Since: r.h.now().Add(-time.Hour), By: "test"}); err != nil {
		t.Fatal(err)
	}
	r.h.DrillFile, r.h.QuiescedFile = filepath.Join(r.dir, "drill"), filepath.Join(r.dir, "quiesced")
}

func TestATakeoverIsUndoneWhenTheGroupIsIdle(t *testing.T) {
	r := newHandoverRig(t)
	refused(t, r.h.Undo(context.Background()), "is not taken over here")
	r.takenOver(t)
	held := false
	r.h.Lock = func() (func(), error) { held = true; return func() { held = false }, nil }
	r.h.Killed = func() bool { // read among the checks
		if !held {
			t.Error("the checks are made under the live decider's run lock")
		}
		return false
	}
	if err := r.h.Undo(context.Background()); err != nil || held {
		t.Fatalf("%v, the lock still held: %v", err, held)
	}
	if _, on, _ := ReadTakeover(r.h.File); on {
		t.Error("still taken over")
	}
	evs, _ := r.h.DB.FailoverEvents(context.Background(), "b", time.Time{}, 0)
	if len(evs) != 1 || evs[0].Kind != "takeover" || !strings.Contains(evs[0].Detail, "no longer decides group b") {
		t.Errorf("an event says so: %+v", evs)
	}
	r.h.Lock, r.h.Killed = nil, nil
	if err := r.h.Takeover(context.Background()); err != nil {
		t.Errorf("and it can be taken over again: %v", err)
	}
}

func TestAnUndoRefusesWhileSomethingIsOpenAndChangesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		setup    func(t *testing.T, r *handoverRig)
		want     string
		leftover bool // refused also where this host no longer decides the group
	}{
		"promoted":           {func(t *testing.T, r *handoverRig) { r.liveState(t, State{Promoted: true}) }, "is promoted", false},
		"the marker":         {func(t *testing.T, r *handoverRig) { r.touch(t, "PROMOTED-REV") }, "marker is set", false},
		"a request is open":  {func(t *testing.T, r *handoverRig) { r.liveState(t, State{Promote: &Request{ID: "x"}}) }, "a request is open", false},
		"the home is down":   {func(t *testing.T, r *handoverRig) { r.liveState(t, State{DownSince: r.h.now()}) }, "is down", false},
		"a plan is running":  {func(t *testing.T, r *handoverRig) { r.plan(t, state.PlanRunning) }, "is running", true},
		"a plan failed":      {func(t *testing.T, r *handoverRig) { r.plan(t, state.PlanFailed) }, "needs a person", false},
		"the kill switch":    {func(t *testing.T, r *handoverRig) { r.h.Killed = func() bool { return true } }, "kill switch", true},
		"a run is under way": {func(t *testing.T, r *handoverRig) { r.h.Lock = func() (func(), error) { return nil, ErrLockBusy } }, "in progress", true},
		"a drill": {func(t *testing.T, r *handoverRig) {
			WriteDrill(r.h.DrillFile, DrillMode{Home: DrillDown, Until: r.h.now().Add(time.Hour)})
		}, "drill mode is on", false},
		"the home is to be started": {func(t *testing.T, r *handoverRig) { StartHomeLater(r.h.QuiescedFile, r.h.now()) }, "start them again", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newHandoverRig(t)
			r.takenOver(t)
			c.setup(t, r)
			refused(t, r.h.Undo(context.Background()), c.want)
			if _, on, _ := ReadTakeover(r.h.File); !on {
				t.Error("nothing is changed")
			}
			r.h.Leftover = true
			if err := r.h.Undo(context.Background()); (err != nil) != c.leftover {
				t.Errorf("on a host that no longer decides the group: %v", err)
			}
		})
	}
}
