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
	w := &drillWorld{answers: map[string][]Answer{}, now: func() time.Time { return now }}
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

// promotedDegraded runs the live decider to a promotion with the given services not started (the owner allows at once).
func promotedDegraded(t *testing.T, failed ...string) liveRig {
	t.Helper()
	r := newLiveRig(t)
	r.w.degraded = failed
	r.takeover(t)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 5)
	a := r.w.asks[0]
	r.w.answers[a.ID] = []Answer{{ID: a.ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 1)
	return r
}

func TestADegradedPromotionIsAPromotionAndIsToldToAPerson(t *testing.T) {
	r := promotedDegraded(t, "start docker/kutt")
	if r.w.promoted != 1 {
		t.Fatalf("one promotion, not one tried again every run: %d", r.w.promoted)
	}
	raw, _, _ := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b"))
	var st State
	if err := json.Unmarshal(raw, &st); err != nil || !st.Promoted || st.Promote != nil {
		t.Fatalf("the group is promoted for failback, the fence and the idle checks: %+v %v", st, err)
	}
	var told *Note
	for i := range r.w.notes {
		if strings.Contains(r.w.notes[i].Title, "did not start") {
			told = &r.w.notes[i]
		}
		if strings.Contains(r.w.notes[i].Title, "blocked") {
			t.Errorf("a degraded promotion is not a blocked failover: %q", r.w.notes[i].Title)
		}
	}
	if told == nil || told.Priority != "high" || !strings.Contains(told.Title, "kutt") || strings.Contains(told.Title, "start docker/") {
		t.Fatalf("a high-priority notice names the service, as a service: %+v", told)
	}
	evs, _ := r.l.DB.FailoverEvents(context.Background(), "b", time.Time{}, 100)
	found := false
	for _, e := range evs {
		found = found || (e.Kind == "promote" && strings.Contains(e.Detail, "degraded: not started: kutt"))
	}
	if !found {
		t.Error("the events say which service did not start")
	}
	if len(r.w.statuses) == 0 || !strings.HasSuffix(r.w.statuses[len(r.w.statuses)-1], "promoted") {
		t.Errorf("Home Assistant is told it is promoted: %v", r.w.statuses)
	}
}

func TestTheRepairOfADegradedPromotionBacksOffAndNagsThenStops(t *testing.T) {
	r := promotedDegraded(t, "start docker/kutt")
	r.w.repairDefault = Repaired{Failed: []string{"start docker/kutt"}}
	start := *r.now
	r.minutes(t, 40)
	var gaps []time.Duration
	for i := 1; i < len(r.w.repairCalls); i++ {
		gaps = append(gaps, r.w.repairCalls[i].Sub(r.w.repairCalls[i-1]))
	}
	if len(r.w.repairCalls) < 5 || r.w.repairCalls[0].Sub(start) > 4*time.Minute {
		t.Fatalf("it tries: %v", r.w.repairCalls)
	}
	for i := 1; i < len(gaps); i++ {
		if gaps[i] < gaps[i-1] {
			t.Errorf("the pause never shrinks: %v", gaps)
		}
	}
	if gaps[len(gaps)-1] < 8*time.Minute || gaps[len(gaps)-1] > repairMax {
		t.Errorf("it backs off towards %s: %v", repairMax, gaps)
	}
	nags := 0
	for _, n := range r.w.notes {
		if strings.Contains(n.Title, "did not start") && n.Priority == "high" {
			nags++
		}
	}
	if nags < 2 || nags > 3 {
		t.Errorf("told at the promotion and reminded about every half hour, not every try: %d in 40 minutes", nags)
	}
	// it starts at last: told once more, and no repair is tried again
	r.w.repairs, r.w.repairDefault = []Repaired{{Started: []string{"start docker/kutt"}}}, Repaired{}
	r.minutes(t, 20)
	calls := len(r.w.repairCalls)
	r.minutes(t, 30)
	started := 0
	for _, n := range r.w.notes {
		if strings.HasSuffix(n.Title, "kutt started") {
			started++
		}
	}
	if started != 1 {
		t.Errorf("a person hears it is up, once: %d", started)
	}
	if len(r.w.repairCalls)-calls > 31 {
		t.Errorf("nothing left to repair: it only looks, at most once a minute: %d", len(r.w.repairCalls)-calls)
	}
}

func TestARepairIsOnlyTriedForAPromotedGroupWithNoFailbackOpen(t *testing.T) {
	r := newLiveRig(t)
	r.w.repairDefault = Repaired{Failed: []string{"start docker/kutt"}}
	ctx := context.Background()
	for name, st := range map[string]State{
		"at home":                 {},
		"a failback is open":      {Promoted: true, Failback: &Request{ID: "x"}},
		"not promoted, a request": {Promote: &Request{ID: "x"}},
	} {
		r.l.repairNext = time.Time{}
		r.l.repairDegraded(ctx, st)
		if len(r.w.repairCalls) != 0 {
			t.Fatalf("%s: no repair", name)
		}
	}
	r.l.repairDegraded(ctx, State{Promoted: true})
	if len(r.w.repairCalls) != 1 {
		t.Errorf("a promoted group with nothing open is repaired: %d", len(r.w.repairCalls))
	}
	r.l.repairDegraded(ctx, State{Promoted: true}) // the back-off holds it off
	if len(r.w.repairCalls) != 1 {
		t.Errorf("and not again at once: %d", len(r.w.repairCalls))
	}
}

func TestADegradedPromotionFailsBackLikeAnyOther(t *testing.T) {
	r := promotedDegraded(t, "start docker/kutt")
	r.w.repairDefault = Repaired{Failed: []string{"start docker/kutt"}}
	*r.obs = Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy} // the home is back: a failback is asked for
	r.minutes(t, 10)
	var fb *Ask
	for i := range r.w.asks {
		if r.w.asks[i].Kind == KindFailback {
			fb = &r.w.asks[i]
		}
	}
	if fb == nil {
		t.Fatalf("a failback is asked for: %+v", r.w.asks)
	}
	r.w.answers[fb.ID] = []Answer{{ID: fb.ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 2)
	if r.w.failed != 1 {
		t.Errorf("the failback runs from a degraded promotion: %+v", r.w)
	}
	raw, _, _ := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b"))
	var st State
	json.Unmarshal(raw, &st)
	if st.Promoted {
		t.Errorf("and the group is at home: %+v", st)
	}
}

// docs/rollout/second-backup.md: a later decider, held by Tier while the one before it can act. It asks once that one cannot; when the first comes back the request
// is cancelled and said, and the hold is recorded once per change. AskOnly is passed to the policy (D2).
func TestALaterDeciderIsHeldAndStandsDownWithANotice(t *testing.T) {
	r := newLiveRig(t)
	r.l.Config = Config{Group: "c", Home: "Prometheus", Backup: "Atlas", What: "Gitea"}
	heraclesActs := true
	r.l.Tier = func(_ context.Context, _ State, drill bool) (bool, bool, string) {
		if heraclesActs && !drill {
			return true, true, "heracles can act: it decides"
		}
		return false, false, ""
	}
	why := ""
	r.l.AskOnly = func(context.Context, State) string { return why }
	r.takeover(t)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 10)
	if len(r.w.asks) != 0 {
		t.Fatalf("held while heracles can act: %+v", r.w.asks)
	}
	heraclesActs = false
	r.minutes(t, 4)
	if len(r.w.asks) == 0 {
		t.Fatal("heracles cannot act: atlas asks")
	}
	id := r.w.asks[0].ID
	heraclesActs = true
	r.minutes(t, 3)
	if len(r.w.notes) != 1 || r.w.notes[0].Title != "Atlas stands down" || !strings.Contains(r.w.notes[0].Body, "heracles can act: it decides; the failover request "+id+" is cancelled") {
		t.Errorf("one notice when it stands down: %+v", r.w.notes)
	}
	if !strings.Contains(strings.Join(r.w.statuses, "|"), id+" "+StatusCancelled) {
		t.Errorf("the request's buttons are told: %v", r.w.statuses)
	}
	evs, _ := r.l.DB.FailoverEvents(context.Background(), "b", time.Time{}, 200)
	var tiers []string
	for _, e := range evs {
		if e.Kind == "tier" {
			tiers = append(tiers, e.Detail)
		}
	}
	if strings.Join(tiers, "|") != "held: heracles can act: it decides|this host decides the group again|held: heracles can act: it decides" {
		t.Errorf("each change recorded once: %q", tiers)
	}
	// D2: the policy is given AskOnly, and a promotion is never taken on silence
	heraclesActs, why = false, "its copy is 45 min behind"
	r.minutes(t, 60)
	if r.w.promoted != 0 || !strings.Contains(r.w.asks[len(r.w.asks)-1].Body, "its copy is 45 min behind") {
		t.Errorf("asked only: promoted %d, %q", r.w.promoted, r.w.asks[len(r.w.asks)-1].Body)
	}
}

// D3 (docs/rollout/second-backup.md): a decider held while its state says it holds the group (its promotion was superseded) forgets that state, so that it never
// fails back a copy it no longer holds.
func TestAHeldDeciderForgetsAPromotionItNoLongerHolds(t *testing.T) {
	r := newLiveRig(t)
	superseded := false
	r.l.Tier = func(context.Context, State, bool) (bool, bool, string) {
		return superseded, false, "this host's promotion was superseded by atlas's"
	}
	r.takeover(t)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 4)
	r.w.answers[r.w.asks[0].ID] = []Answer{{ID: r.w.asks[0].ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 1)
	if r.w.promoted != 1 {
		t.Fatal("promoted")
	}
	superseded = true
	*r.obs = Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}
	r.minutes(t, 60)
	superseded = false // a person reconciled and removed the marker
	r.minutes(t, 60)
	raw, _, _ := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b"))
	var st State
	json.Unmarshal(raw, &st)
	if r.w.failed != 0 || st.Promoted {
		t.Errorf("no failback of a copy it no longer holds: %d failbacks, state %+v", r.w.failed, st)
	}
}

// liveRun runs the decider's loop with the home down and the request allowed, stops it once its promotion is under way, and waits for the loop to end.
func liveRun(t *testing.T, grace time.Duration, promote func(ctx context.Context, stop func()) error) (State, *drillWorld) {
	t.Helper()
	r := newLiveRig(t)
	r.takeover(t)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 5)
	a := r.w.asks[0]
	r.w.answers[a.ID] = []Answer{{ID: a.ID, Verb: Allow, At: *r.now}}
	r.w.notes = nil
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	r.l.Grace = grace
	r.l.Do.Promote = func(ctx context.Context) error { r.w.promoted++; return promote(ctx, stop) }
	done := make(chan struct{})
	go func() { r.l.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the loop did not end")
	}
	raw, _, err := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b"))
	var st State
	if err != nil || json.Unmarshal(raw, &st) != nil {
		t.Fatalf("%s %v", raw, err)
	}
	return st, r.w
}

func TestAStopLetsAPromotionUnderWayFinish(t *testing.T) {
	st, w := liveRun(t, time.Minute, func(ctx context.Context, stop func()) error {
		stop()
		time.Sleep(50 * time.Millisecond)
		return ctx.Err()
	})
	if !st.Promoted || len(w.notes) != 1 || !strings.Contains(w.notes[0].Title, "took over") {
		t.Errorf("finished, saved and told: %+v %+v", st, w.notes)
	}
}

func TestAPromotionThatOutlastsAStopIsNoFailure(t *testing.T) {
	st, w := liveRun(t, 10*time.Millisecond, func(ctx context.Context, stop func()) error {
		stop()
		<-ctx.Done()
		return errors.Join(ErrStopped, ctx.Err())
	})
	if st.Promoted || st.Promote == nil || st.PromoteFails != 0 || !st.PromoteRetry.IsZero() || len(w.notes) != 0 {
		t.Errorf("the request stands for the next start, and nothing is said: %+v %+v", st, w.notes)
	}
}

func TestAStoppingDeciderJudgesAndBeginsNothing(t *testing.T) {
	r := newLiveRig(t)
	r.takeover(t)
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	ctx, stop := context.WithCancel(context.Background())
	r.l.stop = ctx
	r.minutes(t, 2)
	before, _, _ := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b"))
	stop()
	r.minutes(t, 10)
	after, _, _ := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b"))
	if string(before) != string(after) || len(r.w.asks) != 0 {
		t.Errorf("checks cut short by the stop are not an outage: %s, then %s, %+v", before, after, r.w.asks)
	}
}

// leftRig is a live decider at home, whose last promotion left what the test says.
func leftRig(t *testing.T, left Left) (liveRig, *Left, *[]Kind, *error) {
	t.Helper()
	r := newLiveRig(t)
	r.takeover(t)
	var undone []Kind
	var fail error
	r.l.QuiescedFile = QuiescedPath(t.TempDir(), "b")
	r.l.Do.Left = func(_ context.Context, promoted bool) (Left, string) {
		if promoted {
			return LeftNothing, "" // no failback
		}
		return left, ""
	}
	r.l.Do.Abandon = func(_ context.Context, k Kind) error {
		undone = append(undone, k)
		if fail == nil {
			left = LeftNothing
		}
		return fail
	}
	return r, &left, &undone, &fail
}

func TestAPromotionCutShortIsUndoneOnceTheHomeAnswersAndTheHomeStartsAgain(t *testing.T) {
	r, _, undone, _ := leftRig(t, LeftShort)
	var started []string
	bad := 4
	r.l.Do.Unquiesce = func(_ context.Context, ref string) error {
		if started = append(started, ref); len(started) <= bad {
			return errors.New("gitea is not healthy")
		}
		return nil
	}
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 5)
	if len(*undone) != 0 || len(r.w.asks) == 0 {
		t.Fatalf("while the home is down the policy decides, as ever: %v %+v", *undone, r.w.asks)
	}
	*r.obs = Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}
	r.minutes(t, 1)
	if len(*undone) != 1 || (*undone)[0] != KindPromote || len(r.w.notes) != 1 || !strings.Contains(r.w.notes[0].Body, "is undone") {
		t.Fatalf("undone, and said: %v %+v", *undone, r.w.notes)
	}
	if !strings.HasSuffix(r.w.statuses[len(r.w.statuses)-1], StatusCancelled) {
		t.Errorf("the request is cancelled: %v", r.w.statuses)
	}
	r.minutes(t, 2)
	if len(started) != 0 {
		t.Errorf("the home is not asked before its fence can know: %v", started)
	}
	r.minutes(t, 10)
	if len(started) != bad+1 || started[1] == started[0] || started[2] == started[1] {
		t.Errorf("asked until it does, each time by a new name: %v", started)
	}
	if n := r.w.notes[len(r.w.notes)-1]; len(r.w.notes) != 2 || !strings.Contains(n.Title, "does not start") || n.Priority != "high" {
		t.Errorf("a home that does not start them is told, once: %+v", r.w.notes)
	}
	if _, on, _ := ReadQuiesced(r.l.QuiescedFile); on {
		t.Error("done: the record is gone")
	}
}

// The home came back while a promotion ran, and its fence stopped its copies under the marker. The promotion then failed and undid itself: nothing serves until
// the home is asked to start them.
func TestTheHomeStartsAgainAfterAPromotionThatFailed(t *testing.T) {
	r, _, _, _ := leftRig(t, LeftNothing)
	started := 0
	r.l.Do.Unquiesce = func(context.Context, string) error { started++; return nil }
	*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	r.minutes(t, 5)
	r.w.promoteErr = errors.New("pocket-id is not healthy")
	a := r.w.asks[0]
	r.w.answers[a.ID] = []Answer{{ID: a.ID, Verb: Allow, At: *r.now}}
	r.minutes(t, 10)
	if started != 0 {
		t.Errorf("not while the home is down and the promotion is tried again: %d", started)
	}
	*r.obs = Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}
	r.minutes(t, 10)
	if started != 1 {
		t.Errorf("once, when it is back: %d", started)
	}
}

func TestAnUndoThatFailsIsTriedAgainAndTold(t *testing.T) {
	r, _, undone, fail := leftRig(t, LeftShort)
	*fail = errors.New("Cloudflare unreachable")
	started := 0
	r.l.Do.Unquiesce = func(context.Context, string) error { started++; return nil }
	r.minutes(t, 14) // at 0, 1, 3 and 7
	if len(*undone) != 4 || len(r.w.notes) != 1 || r.w.notes[0].Priority != "high" || strings.Contains(r.w.notes[0].Body, "nothing was promoted") {
		t.Errorf("tried after 1, 2, 4 min, told once: %d %+v", len(*undone), r.w.notes)
	}
	if started != 0 {
		t.Error("while the marker may still be there the home is not asked to start")
	}
	*fail = nil
	r.minutes(t, 10)
	if len(*undone) != 5 || started != 1 {
		t.Errorf("then undone, and the home started: %d %d", len(*undone), started)
	}
}

func TestAPromotionThisDeciderDidNotSeeTheEndOf(t *testing.T) {
	saved := func(r liveRig) (st State) {
		raw, _, _ := r.l.DB.LoadShadow(context.Background(), LiveStateKey("b"))
		_ = json.Unmarshal(raw, &st)
		return st
	}
	r, left, undone, _ := leftRig(t, LeftDone)
	r.minutes(t, 1)
	if !saved(r).Promoted || r.w.promoted != 0 || len(r.w.notes) != 1 || !strings.Contains(r.w.notes[0].Title, "took over") {
		t.Errorf("done: the group is promoted, and nothing is run again: %+v %+v", saved(r), r.w.notes)
	}
	r, left, undone, _ = leftRig(t, LeftBegun)
	r.w.promoteErr = errors.New("docker is starting")
	r.l.Do.Promote = r.w.actions().Promote
	r.minutes(t, 1)
	r.w.promoteErr = nil
	if saved(r).Promoted || len(*undone) != 0 {
		t.Errorf("a failure to finish it: %+v", saved(r))
	}
	r.minutes(t, 2)
	if !saved(r).Promoted || r.w.promoted != 2 || len(*undone) != 0 {
		t.Errorf("finished although the home answers: %+v, %d", saved(r), r.w.promoted)
	}
	r, left, undone, _ = leftRig(t, LeftUnclear)
	r.minutes(t, 70)
	if len(*undone) != 0 || r.w.promoted != 0 || len(r.w.notes) != 2 || r.w.notes[0].Priority != "high" || saved(r).Promoted {
		t.Errorf("unclear: nothing is done, and a person is told every hour: %+v", r.w.notes)
	}
	*left = LeftNothing
	r.minutes(t, 5)
	if len(r.w.notes) != 2 {
		t.Errorf("settled: %+v", r.w.notes)
	}
	// so does a later decider that is held because the one before it can act: that one does not know of it
	for _, ahead := range []bool{true, false} {
		r, _, undone, _ = leftRig(t, LeftShort)
		started := 0
		r.l.Do.Unquiesce = func(context.Context, string) error { started++; return nil }
		r.l.Tier = func(context.Context, State, bool) (bool, bool, string) { return true, ahead, "held" }
		*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
		r.minutes(t, 5)
		if len(*undone) != 0 || r.w.promoted != 0 || len(r.w.asks) != 0 {
			t.Errorf("ahead %v: held while the home is down: %v %d %+v", ahead, *undone, r.w.promoted, r.w.asks)
		}
		*r.obs = Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}
		r.minutes(t, 5)
		if want := map[bool]int{true: 1}[ahead]; len(*undone) != want || started != want {
			t.Errorf("ahead %v: undone %d times and the home started %d times, want %d", ahead, len(*undone), started, want)
		}
	}
	// a group in a person's hands is left alone
	r, _, undone, _ = leftRig(t, LeftShort)
	r.obs.Held = true
	r.minutes(t, 5)
	if len(*undone) != 0 || len(r.w.notes) != 0 {
		t.Errorf("held: %v %+v", *undone, r.w.notes)
	}
}

// One of several deciders that did not run for a while does not act on the request it had open: another decider may have asked meanwhile.
func TestASharedGroupsDeciderDropsItsRequestAfterAPause(t *testing.T) {
	for _, shared := range []bool{false, true} {
		r := newLiveRig(t)
		r.l.Shared = shared
		r.takeover(t)
		*r.obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
		r.minutes(t, 5)
		if len(r.w.asks) != 1 {
			t.Fatalf("asked once: %+v", r.w.asks)
		}
		*r.now = r.now.Add(40 * time.Minute) // Hermes was down; the request ran out meanwhile
		r.minutes(t, 1)
		if want := map[bool]int{false: 1, true: 0}[shared]; r.w.promoted != want {
			t.Errorf("shared %v: promoted %d", shared, r.w.promoted)
		}
		r.minutes(t, 4)
		if want := map[bool]int{false: 1, true: 2}[shared]; len(r.w.asks) != want {
			t.Errorf("shared %v: asked %d times", shared, len(r.w.asks))
		}
	}
}
