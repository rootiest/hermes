// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// drillWorld is a drill's real effects, recorded, with the owner's answers given by the test.
type drillWorld struct {
	asks             []Ask
	notes            []Note
	statuses         []string
	answers          map[string][]Answer
	promoted, failed int
	promoteErr       error
	failbackErr      error
	degraded         []string   // Promote succeeds with these services not started
	repairs          []Repaired // each repair answers the next of these, then repairDefault
	repairDefault    Repaired
	repairCalls      []time.Time
	now              func() time.Time
	unquiesce        func(context.Context, string) error
}

func (w *drillWorld) actions() Actions {
	return Actions{
		Ask:     func(a Ask) error { w.asks = append(w.asks, a); return nil },
		Answers: func(id string) []Answer { return w.answers[id] },
		Promote: func(context.Context) error {
			w.promoted++
			if w.promoteErr == nil && len(w.degraded) > 0 {
				return &DegradedPromotion{Failed: w.degraded}
			}
			return w.promoteErr
		},
		Failback: func(context.Context) error { w.failed++; return w.failbackErr },
		Notify:   func(n Note) { w.notes = append(w.notes, n) },
		Status:   func(id, st string) { w.statuses = append(w.statuses, id+" "+st) },

		Repair: func(context.Context) (Repaired, error) {
			w.repairCalls = append(w.repairCalls, w.now())
			if len(w.repairs) == 0 {
				return w.repairDefault, nil
			}
			r := w.repairs[0]
			w.repairs = w.repairs[1:]
			return r, nil
		},
		Unquiesce: w.unquiesce,
	}
}

func drillRig(t *testing.T) (*Drill, *drillWorld, *time.Time) {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 10, 19, 22, 0, 0, 0, time.UTC)
	w := &drillWorld{answers: map[string][]Answer{}}
	d := &Drill{Group: "d", Config: Config{Group: "d", Home: "Atlas", Backup: "Heracles", What: "drill", Request: time.Minute, Failback: time.Minute},
		File: DrillPath(t.TempDir(), "d"), DB: db, Do: w.actions(), Now: func() time.Time { return now }}
	return d, w, &now
}

func (d *Drill) runFor(t *testing.T, now *time.Time, steps int) {
	t.Helper()
	for i := 0; i < steps; i++ {
		if err := d.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(DrillEvery)
	}
}

func TestADrillPromotesAndFailsBackForRealOnMadeUpChecks(t *testing.T) {
	d, w, now := drillRig(t)
	d.runFor(t, now, 10)
	if len(w.asks) != 0 || w.promoted != 0 {
		t.Fatalf("outside drill mode nothing is judged: %+v", w)
	}
	if err := WriteDrill(d.File, DrillMode{Home: DrillDown, Until: now.Add(DrillFor)}); err != nil {
		t.Fatal(err)
	}
	d.runFor(t, now, 4) // down for a minute: the request
	if len(w.asks) != 1 || w.asks[0].Kind != KindPromote || !strings.HasPrefix(w.asks[0].Title, "DRILL: ") || !strings.HasPrefix(w.asks[0].ID, "drill-") {
		t.Fatalf("a drill's request is marked as one: %+v", w.asks)
	}
	if w.promoted != 0 {
		t.Fatal("nothing is done before the owner allows it")
	}
	id := w.asks[0].ID
	w.answers[id] = []Answer{{ID: id, Verb: Allow, At: *now}}
	d.runFor(t, now, 1)
	if w.promoted != 1 {
		t.Fatalf("Allow promotes at once: %+v", w)
	}
	// the home comes back: after a minute the failback is asked for, and allowed
	if err := WriteDrill(d.File, DrillMode{Home: DrillUp, Until: now.Add(DrillFor)}); err != nil {
		t.Fatal(err)
	}
	d.runFor(t, now, 4)
	var fb *Ask
	for i := range w.asks {
		if w.asks[i].Kind == KindFailback {
			fb = &w.asks[i]
		}
	}
	if fb == nil || !strings.HasPrefix(fb.Title, "DRILL: ") {
		t.Fatalf("the failback is asked for: %+v", w.asks)
	}
	w.answers[fb.ID] = []Answer{{ID: fb.ID, Verb: Allow, At: *now}}
	d.runFor(t, now, 1)
	if w.failed != 1 {
		t.Fatalf("Allow fails back: %+v", w)
	}
	for _, n := range w.notes {
		if !strings.HasPrefix(n.Title, "DRILL: ") {
			t.Errorf("every note of a drill says so: %q", n.Title)
		}
	}
	evs, err := d.DB.FailoverEvents(context.Background(), "d", time.Time{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, e := range evs {
		kinds[e.Kind]++
	}
	if kinds["drill"] < 2 || kinds["ask"] < 2 || kinds["promote"] != 2 || kinds["failback"] != 2 {
		t.Errorf("the drill is recorded (mode, requests, each plan started and done): %v", kinds)
	}
}

func TestDrillModeExpiresOnItsOwn(t *testing.T) {
	d, w, now := drillRig(t)
	if err := WriteDrill(d.File, DrillMode{Home: DrillDown, Until: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	d.runFor(t, now, 10)
	if _, err := os.Stat(d.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the expired file is removed: %v", err)
	}
	if len(w.asks) != 0 {
		t.Errorf("a minute of drill mode, then nothing: the request comes at the end of the minute only if still on: %+v", w.asks)
	}
}

func TestAFailedDrillPromotionIsRecordedAndReturned(t *testing.T) {
	d, w, now := drillRig(t)
	w.promoteErr = errors.New("no room")
	WriteDrill(d.File, DrillMode{Home: DrillDown, Until: now.Add(DrillFor)})
	d.runFor(t, now, 4)
	id := w.asks[0].ID
	w.answers[id] = []Answer{{ID: id, Verb: Allow, At: *now}}
	d.runFor(t, now, 1)
	evs, _ := d.DB.FailoverEvents(context.Background(), "d", time.Time{}, 100)
	found := false
	for _, e := range evs {
		found = found || (e.Kind == "promote" && strings.Contains(e.Detail, "failed: no room"))
	}
	if w.promoted != 1 || !found {
		t.Errorf("the failure is recorded: %d %+v", w.promoted, evs)
	}
}

func TestADrillFileIsCheckedWhenRead(t *testing.T) {
	p := filepath.Join(t.TempDir(), "drill-d.json")
	if _, on, err := ReadDrill(p); on || err != nil {
		t.Errorf("none: %v %v", on, err)
	}
	os.WriteFile(p, []byte(`{"home":"sideways"}`), 0o600)
	if _, _, err := ReadDrill(p); err == nil {
		t.Error("an unknown home state")
	}
	os.WriteFile(p, []byte(`{`), 0o600)
	if _, _, err := ReadDrill(p); err == nil {
		t.Error("not JSON")
	}
	if err := WriteDrill(p, DrillMode{Home: DrillUp, Until: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if m, on, err := ReadDrill(p); !on || err != nil || m.Home != DrillUp {
		t.Errorf("%+v %v %v", m, on, err)
	}
}

// A group without a pool reads in a drill as it does for real: the witnesses' view, no pool (found in group B's drill, 2026-10-26, which
// printed pool=unhealthy for a group that had none).
func TestDrillChecksOfAGroupWithoutAPoolNameNoPool(t *testing.T) {
	for _, c := range []struct {
		down, noPool bool
		want         string
	}{
		{true, false, "http=down tailscale=down pool=unhealthy"},
		{false, false, "http=up tailscale=up pool=healthy"},
		{true, true, "http=down tailscale=down edge=down (drill mode)"},
		{false, true, "http=up tailscale=up edge=up"},
	} {
		o := DrillObs(c.down, c.noPool)
		if got := o.String(); got != c.want {
			t.Errorf("DrillObs(%v, %v) = %q, want %q", c.down, c.noPool, got, c.want)
		}
		if want := map[bool]Pool{true: PoolUnhealthy, false: PoolHealthy}[c.down]; o.Pool != want {
			t.Errorf("DrillObs(%v, %v).Pool = %v, want %v: the policy reads the same", c.down, c.noPool, o.Pool, want)
		}
	}
}
