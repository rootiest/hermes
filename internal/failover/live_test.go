// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type liveRig struct {
	l      *Live
	w      *drillWorld
	now    *time.Time
	obs    *Obs
	looked *int
}

func newLiveRig(t *testing.T) liveRig {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	obs := Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}
	looked := 0
	w := &drillWorld{answers: map[string][]Answer{}}
	l := &Live{Group: "b", Config: Config{Group: "b", Home: "Heracles", Backup: "Atlas", What: "the support desk"},
		Observe: func(context.Context) Obs { looked++; return obs }, File: TakeoverPath(t.TempDir(), "b"), DB: db, Do: w.actions(),
		Now: func() time.Time { return now }}
	return liveRig{l: l, w: w, now: &now, obs: &obs, looked: &looked}
}

func (r liveRig) minutes(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := r.l.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		*r.now = r.now.Add(LiveEvery)
	}
}

func (r liveRig) takeover(t *testing.T) {
	t.Helper()
	if err := WriteTakeover(r.l.File, Takeover{Since: *r.now, By: "test"}); err != nil {
		t.Fatal(err)
	}
}

func TestALiveDeciderDoesNothingUntilTheGroupIsTakenOver(t *testing.T) {
	r := newLiveRig(t)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 10)
	if *r.looked != 0 || len(r.w.asks) != 0 || r.w.promoted != 0 {
		t.Fatalf("not taken over: not even a check is made: looked %d, %+v", *r.looked, r.w)
	}
}

func TestALiveDeciderAsksAndActsForReal(t *testing.T) {
	r := newLiveRig(t)
	r.takeover(t)
	r.minutes(t, 2)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 5)
	if len(r.w.asks) == 0 || r.w.asks[0].Kind != KindPromote {
		t.Fatalf("the home is down for 3 minutes: it asks: %+v", r.w.asks)
	}
	a := r.w.asks[0]
	if strings.HasPrefix(a.ID, "drill-") || strings.HasPrefix(a.Title, "DRILL") {
		t.Errorf("a live request is not marked as a drill: %+v", a)
	}
	if r.w.promoted != 0 {
		t.Fatal("nothing is done before the owner allows it")
	}
	r.w.answers[a.ID] = []Answer{{ID: a.ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 1)
	if r.w.promoted != 1 {
		t.Fatalf("Allow promotes: %+v", r.w)
	}
	// its own state, not the shadow's
	if raw, _, _ := r.l.DB.LoadShadow(context.Background(), "b"); raw != nil {
		t.Error("the shadow's state is not touched")
	}
	if raw, _, _ := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b")); raw == nil {
		t.Error("the live state is saved")
	}
	evs, _ := r.l.DB.FailoverEvents(context.Background(), "b", time.Time{}, 100)
	kinds := map[string]int{}
	for _, e := range evs {
		kinds[e.Kind]++
	}
	if kinds["live"] != 1 || kinds["ask"] < 1 || kinds["promote"] != 2 {
		t.Errorf("recorded: the takeover, the request, the plan started and done: %v", kinds)
	}
}

func TestAnEarlierTakeoversStateIsNotKept(t *testing.T) {
	r := newLiveRig(t)
	r.takeover(t)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 2) // down for two minutes: not yet asked
	// handback, a long while later a takeover again
	if err := RemoveTakeover(r.l.File); err != nil {
		t.Fatal(err)
	}
	r.minutes(t, 30)
	r.takeover(t)
	r.minutes(t, 1) // down for one minute by the new run's count
	if len(r.w.asks) != 0 {
		t.Fatalf("the down time before the handback does not count: %+v", r.w.asks)
	}
}

func TestTheShadowStopsWhenTheGroupIsTakenOver(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	looked := 0
	paused := false
	s := &Shadow{Group: "b", Config: Config{Group: "b", Home: "Heracles", Backup: "Atlas", What: "x"}, DB: db,
		Observe: func(context.Context) Obs { looked++; return Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy} }, Paused: func() bool { return paused }}
	if err := s.RunOnce(context.Background()); err != nil || looked != 1 {
		t.Fatalf("running: %v %d", err, looked)
	}
	paused = true
	if err := s.RunOnce(context.Background()); err != nil || looked != 1 {
		t.Fatalf("taken over: the shadow makes no check: %v %d", err, looked)
	}
}
