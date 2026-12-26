// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package selffence

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)

const after = 2 * time.Minute

func at(min float64) time.Time { return t0.Add(time.Duration(min * float64(time.Minute))) }
func pinned(b bool) *bool      { return &b }

// cutOff runs looks every 15 s with neither the internet nor the decider, from t0 to the given minute.
func cutOff(t *testing.T, st State, until float64) (State, []Action) {
	t.Helper()
	var acts []Action
	for m := 0.0; m <= until; m += 0.25 {
		var a Action
		st, a, _ = Decide(st, Facts{Now: at(m)}, "atlas", after)
		if a != None {
			acts = append(acts, a)
		}
	}
	return st, acts
}

func TestAHomeCutOffStopsItsCopiesAfterSelfFenceAfterAndOnce(t *testing.T) {
	st, acts := cutOff(t, State{}, 1.75)
	if len(acts) != 0 || st.Fenced {
		t.Fatalf("1m45s cut off is not yet enough: %v %+v", acts, st)
	}
	st, acts = cutOff(t, State{}, 5)
	if len(acts) != 1 || acts[0] != Stop || !st.Fenced || !st.From.Equal(t0) {
		t.Fatalf("it stops at 2m, once, and remembers when the isolation began: %v %+v", acts, st)
	}
}

func TestSeeingEitherTheInternetOrTheDeciderIsNotIsolation(t *testing.T) {
	st := State{}
	for m := 0.0; m < 10; m += 0.25 {
		var a Action
		st, a, _ = Decide(st, Facts{Now: at(m), Internet: m < 5, Decider: m >= 5}, "atlas", after)
		if a != None {
			t.Fatalf("minute %v: %s", m, a)
		}
	}
	// a short cut, then the internet back, then cut again: the clock starts over
	st, _, _ = Decide(State{}, Facts{Now: at(0)}, "atlas", after)
	st, _, _ = Decide(st, Facts{Now: at(1.5), Internet: true}, "atlas", after)
	st, a, _ := Decide(st, Facts{Now: at(2)}, "atlas", after)
	if a != None || !st.IsolatedSince.Equal(at(2)) {
		t.Errorf("a new isolation counts from its own start: %s %+v", a, st)
	}
}

func TestTheDeciderSaysWhetherTheGroupMoved(t *testing.T) {
	fenced, _ := cutOff(t, State{}, 3)
	for name, c := range map[string]struct {
		p    Placement
		want Action
	}{
		"still the owner, since long before":  {Placement{Owner: "atlas", Since: t0.Add(-time.Hour)}, Start},
		"promoted":                            {Placement{Owner: "heracles", Since: at(4), Marker: true}, Release},
		"the marker is set":                   {Placement{Owner: "atlas", Since: t0.Add(-time.Hour), Marker: true}, Release},
		"moved and back while it was cut off": {Placement{Owner: "atlas", Since: at(5)}, Release},
		"the owner since the isolation began": {Placement{Owner: "atlas", Since: t0}, Start},
	} {
		st, a, why := Decide(fenced, Facts{Now: at(6), Decider: true, Placement: &c.p}, "atlas", after)
		if a != c.want || st.Fenced {
			t.Errorf("%s: %s (%s) %+v, want %s", name, a, why, st, c.want)
		}
	}
}

func TestWithoutTheDeciderCloudflareSaysWhetherAPromotionBegan(t *testing.T) {
	fenced, _ := cutOff(t, State{}, 3)
	if _, a, _ := Decide(fenced, Facts{Now: at(6), Internet: true, PoolPinned: pinned(false)}, "atlas", after); a != Start {
		t.Errorf("the internet back and the pool not pinned: no promotion began: %s", a)
	}
	for name, f := range map[string]Facts{
		"the pool is pinned":                {Now: at(6), Internet: true, PoolPinned: pinned(true)},
		"Cloudflare cannot be asked":        {Now: at(6), Internet: true},
		"the decider answers, no placement": {Now: at(6), Decider: true},
	} {
		st, a, _ := Decide(fenced, f, "atlas", after)
		if a != None || !st.Fenced {
			t.Errorf("%s: it waits, the copies stopped: %s %+v", name, a, st)
		}
	}
}

func TestTheKillSwitchStopsAndStartsNothing(t *testing.T) {
	st := State{}
	for m := 0.0; m <= 5; m += 0.25 {
		var a Action
		if st, a, _ = Decide(st, Facts{Now: at(m), Killed: true}, "atlas", after); a != None {
			t.Fatalf("killed: %s", a)
		}
	}
	fenced, _ := cutOff(t, State{}, 3)
	st, a, _ := Decide(fenced, Facts{Now: at(6), Decider: true, Placement: &Placement{Owner: "atlas"}, Killed: true}, "atlas", after)
	if a != None || !st.Fenced {
		t.Errorf("killed after a stop: the copies stay stopped and the fence is kept: %s %+v", a, st)
	}
}

func yesNo(b bool) *bool { return &b }

func TestADeciderCutOffTooIsNoSightOfTheWorldWhenALaterOneMayAct(t *testing.T) {
	silent, on, off := Later{Host: "atlas"}, Later{Host: "atlas", Answers: true, Online: yesNo(true)}, Later{Host: "atlas", Answers: true, Online: yesNo(false)}
	for name, c := range map[string]struct {
		f    Facts
		stop bool
	}{
		"one backup, the decider cut off too":               {Facts{Decider: true, DeciderOnline: yesNo(false)}, false},
		"one backup, a decider that does not say":           {Facts{Decider: true}, false},
		"the later one silent, the decider cut off too":     {Facts{Decider: true, DeciderOnline: yesNo(false), Later: []Later{silent}}, true},
		"the later one silent, a decider that says nothing": {Facts{Decider: true, Later: []Later{silent}}, true},
		"the later one silent, the decider online":          {Facts{Decider: true, DeciderOnline: yesNo(true), Later: []Later{silent}}, false},
		"the later one answers":                             {Facts{Decider: true, DeciderOnline: yesNo(false), Later: []Later{off}}, false},
		"the second later one silent, the first cut off":    {Facts{Decider: true, Later: []Later{off, silent}}, true},
		"the second later one silent, the first online":     {Facts{Decider: true, Later: []Later{on, silent}}, false},
		"the internet, and no one answers":                  {Facts{Internet: true, Later: []Later{silent}}, false},
		"no decider, a later one answers":                   {Facts{Later: []Later{on}}, true},
	} {
		st, stopped := State{}, false
		for m := 0.0; m <= 3; m += 0.25 {
			var a Action
			c.f.Now = at(m)
			st, a, _ = Decide(st, c.f, "daedalus", after)
			if a == Stop {
				stopped = true
				if m != 2 {
					t.Errorf("%s: stopped at minute %v", name, m)
				}
			}
		}
		if stopped != c.stop {
			t.Errorf("%s: stopped %v, want %v", name, stopped, c.stop)
		}
	}
}

// A decider back with the home may not have heard yet that a later one promoted.
func TestTheDecidersWordNeedsEachLaterOnesToo(t *testing.T) {
	fenced, _ := cutOff(t, State{}, 3)
	home := &Placement{Owner: "atlas", Since: t0.Add(-time.Hour)}
	holds := func(b *bool) []Later { return []Later{{Host: "iolaus", Answers: b != nil, Holds: b}} }
	for name, c := range map[string]struct {
		f    Facts
		want Action
	}{
		"the later one holds the group":                         {Facts{Internet: true, Decider: true, Placement: home, Later: holds(yesNo(true)), PoolPinned: pinned(true)}, Release},
		"the later one holds it, the decider silent":            {Facts{Internet: true, Later: holds(yesNo(true))}, Release},
		"the later one does not":                                {Facts{Internet: true, Decider: true, Placement: home, Later: holds(yesNo(false))}, Start},
		"the later one silent, the target at home":              {Facts{Internet: true, Decider: true, Placement: home, Later: holds(nil), PoolPinned: pinned(false)}, Start},
		"the later one silent, the target elsewhere":            {Facts{Internet: true, Decider: true, Placement: home, Later: holds(nil), PoolPinned: pinned(true)}, None},
		"the later one silent, the target cannot be read":       {Facts{Internet: true, Decider: true, Placement: home, Later: holds(nil)}, None},
		"only the later one answers, the target cannot be read": {Facts{Internet: true, Later: holds(yesNo(false))}, None},
	} {
		c.f.Now = at(6)
		if st, a, why := Decide(fenced, c.f, "atlas", after); a != c.want || st.Fenced != (c.want == None) {
			t.Errorf("%s: %s (%s), want %s", name, a, why, c.want)
		}
	}
}
