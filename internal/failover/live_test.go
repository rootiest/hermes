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

func TestADrillOfALiveGroupUsesTheLiveStateAndMarksWhatItSends(t *testing.T) {
	r := newLiveRig(t)
	r.l.DrillFile = DrillPath(t.TempDir(), "b")
	r.takeover(t)
	r.minutes(t, 2)
	looked := *r.looked
	if err := WriteDrill(r.l.DrillFile, DrillMode{Home: DrillDown, Until: r.now.Add(DrillFor)}); err != nil {
		t.Fatal(err)
	}
	r.minutes(t, 3) // the real checks say the home is up; the drill's say down, and a drill asks after a minute
	if *r.looked != looked {
		t.Error("in drill mode the real checks are not made")
	}
	if len(r.w.asks) == 0 || !strings.HasPrefix(r.w.asks[0].Title, "DRILL: ") || !strings.HasPrefix(r.w.asks[0].ID, "drill-") {
		t.Fatalf("a drill's request is marked as one, and named like one: %+v", r.w.asks)
	}
	a := r.w.asks[0]
	r.w.answers[a.ID] = []Answer{{ID: a.ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 1)
	if r.w.promoted != 1 {
		t.Fatalf("Allow promotes, for real: %+v", r.w)
	}
	if len(r.w.notes) == 0 {
		t.Fatal("the promotion is told")
	}
	for _, n := range r.w.notes {
		if !strings.HasPrefix(n.Title, "DRILL: ") {
			t.Errorf("every notice of a drill says so: %q", n.Title)
		}
	}
	// the drill ends (or expires) with the group promoted: the live state is promoted, so the real decider takes it from here
	if err := os.Remove(r.l.DrillFile); err != nil {
		t.Fatal(err)
	}
	r.minutes(t, 1)
	raw, _, _ := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b"))
	var st State
	if err := json.Unmarshal(raw, &st); err != nil || !st.Promoted {
		t.Fatalf("the group stays promoted in the live state: %+v %v", st, err)
	}
	if *r.looked <= looked {
		t.Error("and the real checks are made again")
	}
}

func TestTheHomesServicesAreStartedAgainWhenADrillEndsUnpromoted(t *testing.T) {
	r := newLiveRig(t)
	dir := t.TempDir()
	r.l.DrillFile, r.l.QuiescedFile = DrillPath(dir, "b"), QuiescedPath(dir, "b")
	var started []string
	failing := true
	r.w.unquiesce = func(_ context.Context, ref string) error {
		started = append(started, ref)
		if failing {
			return errors.New("the home does not answer")
		}
		return nil
	}
	r.l.Do = r.w.actions()
	r.takeover(t)
	WriteQuiesced(r.l.QuiescedFile, Quiesced{Since: *r.now, Ref: "drill-q-1"})
	WriteDrill(r.l.DrillFile, DrillMode{Home: DrillDown, Until: r.now.Add(10 * time.Minute)})
	r.minutes(t, 1)
	if len(started) != 0 {
		t.Fatalf("while a drill is on the home stays stopped: %v", started)
	}
	os.Remove(r.l.DrillFile)
	r.minutes(t, 1)
	if len(started) != 1 || started[0] != "drill-q-1" {
		t.Fatalf("a drill that ended with nothing promoted: the home's services are started again, by the request that stopped them: %v", started)
	}
	if _, on, _ := ReadQuiesced(r.l.QuiescedFile); !on {
		t.Error("a failure leaves the record, so it is tried again")
	}
	failing = false
	r.minutes(t, 1)
	if len(started) != 2 {
		t.Fatalf("tried again: %v", started)
	}
	if _, on, _ := ReadQuiesced(r.l.QuiescedFile); on {
		t.Error("done: the record is gone")
	}
	r.minutes(t, 2)
	if len(started) != 2 {
		t.Errorf("and not asked again: %v", started)
	}
}

func TestAPromotedGroupIsNotQuiescedBackUp(t *testing.T) {
	r := newLiveRig(t)
	dir := t.TempDir()
	r.l.QuiescedFile = QuiescedPath(dir, "b")
	started := 0
	r.w.unquiesce = func(context.Context, string) error { started++; return nil }
	r.l.Do = r.w.actions()
	r.takeover(t)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 5)
	a := r.w.asks[0]
	r.w.answers[a.ID] = []Answer{{ID: a.ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 1)
	WriteQuiesced(r.l.QuiescedFile, Quiesced{Since: *r.now, Ref: "q"})
	r.minutes(t, 3)
	if started != 0 {
		t.Errorf("while the group is promoted its failback brings the home up, not this: %d", started)
	}
}

func TestAPanicInTheLiveDeciderIsAnErrorNotACrash(t *testing.T) {
	r := newLiveRig(t)
	r.takeover(t)
	boom := true
	r.l.Observe = func(context.Context) Obs {
		if boom {
			panic("nil pointer dereference")
		}
		return Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}
	}
	err := r.l.runSafely(context.Background())
	if err == nil || !strings.Contains(err.Error(), "a panic in the live decider") || !strings.Contains(err.Error(), "nil pointer dereference") {
		t.Fatalf("%v", err)
	}
	boom = false
	if err := r.l.runSafely(context.Background()); err != nil {
		t.Errorf("the next run is a normal one: %v", err)
	}
}

func TestAFailedFailbackInADrillIsAskedAgainAfterTwoMinutesNotAnHour(t *testing.T) {
	r := newLiveRig(t)
	r.l.DrillFile = DrillPath(t.TempDir(), "b")
	r.takeover(t)
	WriteDrill(r.l.DrillFile, DrillMode{Home: DrillDown, Until: r.now.Add(DrillFor)})
	r.minutes(t, 3)
	a := r.w.asks[0]
	r.w.answers[a.ID] = []Answer{{ID: a.ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 1)
	WriteDrill(r.l.DrillFile, DrillMode{Home: DrillUp, Until: r.now.Add(DrillFor)})
	r.minutes(t, 3)
	var fb *Ask
	for i := range r.w.asks {
		if r.w.asks[i].Kind == KindFailback {
			fb = &r.w.asks[i]
		}
	}
	if fb == nil {
		t.Fatalf("the failback is asked for: %+v", r.w.asks)
	}
	r.w.failbackErr = errors.New("lending memos: attempt to write a readonly database")
	r.w.answers[fb.ID] = []Answer{{ID: fb.ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 1)
	if r.w.failed != 1 {
		t.Fatalf("the failback was tried: %+v", r.w)
	}
	asked := len(r.w.asks)
	r.minutes(t, 1)
	if len(r.w.asks) != asked {
		t.Fatal("not at once")
	}
	r.w.failbackErr = nil
	r.minutes(t, 2)
	if len(r.w.asks) != asked+1 || r.w.asks[asked].Kind != KindFailback || !strings.HasPrefix(r.w.asks[asked].ID, "drill-") || r.w.asks[asked].ID == fb.ID {
		t.Errorf("a drill asks again two minutes after the failure (not an hour), with a fresh drill request: %+v", r.w.asks[asked:])
	}
}
