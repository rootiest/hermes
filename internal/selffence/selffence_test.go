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

// aged gives a placement the age it has for a decider whose clock is right.
func aged(p Placement, now time.Time) *Placement { p.Age = now.Sub(p.Since); return &p }
func pinned(b bool) *bool                        { return &b }

// cutOff runs looks every 15 s with neither the internet nor the decider, from t0 to the given minute.
func cutOff(t *testing.T, st State, until float64) (State, []Action) {
	t.Helper()
	var acts []Action
	for m := 0.0; m <= until; m += 0.25 {
		var a Action
		st, a, _ = Decide(st, Facts{Now: at(m)}, "atlas", after)
		if a != None && a != Keep {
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
		"still the owner, since long before":              {Placement{Owner: "atlas", Since: t0.Add(-time.Hour)}, Start},
		"promoted":                                        {Placement{Owner: "heracles", Since: at(4), Marker: true}, Release},
		"the marker is set":                               {Placement{Owner: "atlas", Since: t0.Add(-time.Hour), Marker: true}, Release},
		"moved and back while it was cut off":             {Placement{Owner: "atlas", Since: at(5)}, Release},
		"the owner since the isolation began: in doubt":   {Placement{Owner: "atlas", Since: t0}, Release},
		"the owner since well before the isolation began": {Placement{Owner: "atlas", Since: at(-1)}, Start},
	} {
		st, a, why := Decide(fenced, Facts{Now: at(6), Decider: true, Placement: aged(c.p, at(6))}, "atlas", after)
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
	st, a, _ := Decide(fenced, Facts{Now: at(6), Decider: true, Placement: &Placement{Owner: "atlas", Age: time.Hour}, Killed: true}, "atlas", after)
	if a != None || !st.Fenced {
		t.Errorf("killed after a stop: the copies stay stopped and the fence is kept: %s %+v", a, st)
	}
}

// A promotion points the group's target before it sets its marker: the decider's word from just before the marker is not enough.
func TestATargetThatMovedIsAPromotionUnderWay(t *testing.T) {
	fenced, _ := cutOff(t, State{}, 3)
	f := Facts{Now: at(6), Internet: true, Decider: true, Placement: aged(Placement{Owner: "atlas", Since: t0.Add(-time.Hour)}, at(6)), PoolPinned: pinned(true)}
	if _, a, why := Decide(fenced, f, "atlas", after); a != None {
		t.Errorf("it waits: %s (%s)", a, why)
	}
	f.Now, f.PoolPinned = at(6.25), nil
	if _, a, _ := Decide(fenced, f, "atlas", after); a != Start {
		t.Errorf("a target that cannot be read (its token expired) leaves it to the decider: %s", a)
	}
}

func yesNo(b bool) *bool { return &b }

func TestADeciderCutOffTooIsNoSightOfTheWorldWhenALaterOneMayAct(t *testing.T) {
	silent, on, off := Later{Host: "atlas"}, Later{Host: "atlas", Answers: true, Online: yesNo(true)}, Later{Host: "atlas", Answers: true, Online: yesNo(false)}
	for name, c := range map[string]struct {
		f    Facts
		stop bool
	}{
		"one backup, the decider cut off too":                            {Facts{Decider: true, DeciderOnline: yesNo(false)}, false},
		"one backup, a decider that does not say":                        {Facts{Decider: true}, false},
		"the later one silent, the decider cut off too":                  {Facts{Decider: true, DeciderOnline: yesNo(false), Later: []Later{silent}}, true},
		"the later one silent, a decider that says nothing":              {Facts{Decider: true, Later: []Later{silent}}, true},
		"the later one silent, the decider online":                       {Facts{Decider: true, DeciderOnline: yesNo(true), Later: []Later{silent}}, false},
		"the later one answers":                                          {Facts{Decider: true, DeciderOnline: yesNo(false), Later: []Later{off}}, false},
		"the second later one silent, the first cut off":                 {Facts{Decider: true, Later: []Later{off, silent}}, true},
		"the later one silent, the decider online and not deciding":      {Facts{Decider: true, DeciderOnline: yesNo(true), DeciderAbstains: true, Later: []Later{silent}}, true},
		"the later one answers, the decider online and not deciding":     {Facts{Decider: true, DeciderOnline: yesNo(true), DeciderAbstains: true, Later: []Later{off}}, false},
		"one backup, which does not decide":                              {Facts{Decider: true, DeciderAbstains: true}, false},
		"the second later one silent, the first online and not deciding": {Facts{Decider: true, Later: []Later{{Host: "x", Answers: true, Online: yesNo(true), Abstains: true}, silent}}, true},
		"the second later one silent, the first online":                  {Facts{Decider: true, Later: []Later{on, silent}}, false},
		"the internet, and no one answers":                               {Facts{Internet: true, Later: []Later{silent}}, false},
		"no decider, a later one answers":                                {Facts{Later: []Later{on}}, true},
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
	home := aged(Placement{Owner: "atlas", Since: t0.Add(-time.Hour)}, at(6))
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

func TestTimeWithoutALookCountsAsCutOff(t *testing.T) {
	for name, c := range map[string]struct {
		gap  float64
		want Action
	}{
		"a restart of the daemon": {0.75, None},
		"a host that was down":    {5, Stop},
	} {
		st, _, _ := Decide(State{}, Facts{Now: at(0), Internet: true}, "atlas", after)
		if _, a, _ := Decide(st, Facts{Now: at(c.gap)}, "atlas", after); a != c.want {
			t.Errorf("%s: %q, want %q", name, a, c.want)
		}
		if _, a, _ := Decide(st, Facts{Now: at(c.gap), Internet: true}, "atlas", after); a != None {
			t.Errorf("%s, back online: %q", name, a)
		}
	}
}

func TestAHomeThatHadItsDataBackIsHeldOnlyByANewerPromotion(t *testing.T) {
	st := State{}
	for m := 0.0; m <= 3; m += 0.25 {
		st, _, _ = Decide(st, Facts{Now: at(m), Received: true}, "atlas", after)
	}
	for name, c := range map[string]struct {
		f    Facts
		want Action
	}{
		"the promotion it came back from": {Facts{Placement: &Placement{Owner: "heracles", Since: t0.Add(-time.Hour), Marker: true}, PoolPinned: pinned(true)}, Start},
		"the later backup's":              {Facts{Placement: &Placement{Owner: "iolaus", Since: t0.Add(-time.Hour)}, Later: []Later{{Host: "iolaus", Answers: true, Holds: yesNo(true)}}}, Start},
		"the failback ended meanwhile":    {Facts{Placement: &Placement{Owner: "atlas", Since: at(2)}}, Start},
		"a newer promotion":               {Facts{Placement: &Placement{Owner: "heracles", Since: at(5), Marker: true}}, Release},
		"a newer one just marked":         {Facts{Placement: &Placement{Owner: "atlas", Since: at(2), Marker: true}}, Release},
		"a newer one of the later backup": {Facts{Placement: &Placement{Owner: "atlas", Since: at(2)}, Later: []Later{{Host: "iolaus", Answers: true, Holds: yesNo(true)}}}, Release},
	} {
		c.f.Now, c.f.Internet, c.f.Decider, c.f.Placement = at(9), true, true, aged(*c.f.Placement, at(9))
		if _, a, why := Decide(st, c.f, "atlas", after); a != c.want {
			t.Errorf("%s: %q (%s), want %q", name, a, why, c.want)
		}
	}
}

// The decider's clock and the home's differ. Whether the group moved is told by the owner and epoch the decider named before the cut, and without such
// a word by ages, each by its own host's clock: never by a time of one host against a time of the other.
func TestTheClocksOfTwoHostsAreNeverCompared(t *testing.T) {
	for _, skew := range []time.Duration{-5 * time.Minute, -5 * time.Second, 0, 5 * time.Second, 5 * time.Minute} {
		// says is what heracles, which decides, says at a time of the home's, of an owner since another
		says := func(now, since time.Time, owner string, epoch int64, marker bool) *Placement {
			return &Placement{Host: "heracles", Owner: owner, Epoch: epoch, Since: since.Add(skew), Age: now.Sub(since), Marker: marker}
		}
		for name, c := range map[string]struct {
			before, back *Placement // before the cut (nil: no word), and at minute 9
			received     bool
			later        *bool // whether iolaus, the later backup, has its marker
			want         Action
		}{
			"home since a moment before the cut":        {says(at(-0.5), at(-1), "atlas", 3, false), says(at(9), at(-1), "atlas", 3, false), false, yesNo(false), Start},
			"no word from before, home for an hour":     {nil, says(at(9), at(-60), "atlas", 3, false), false, yesNo(false), Start},
			"no word from before, home since the cut":   {nil, says(at(9), at(0), "atlas", 3, false), false, yesNo(false), Release},
			"no word from before, home since it":        {nil, says(at(9), at(4), "atlas", 3, false), false, yesNo(false), Release},
			"moved and back while it was cut off":       {says(at(-0.5), at(-60), "atlas", 3, false), says(at(9), at(4), "atlas", 5, false), false, yesNo(false), Release},
			"the failback ended as the cut began":       {says(at(-0.5), at(-60), "heracles", 2, true), says(at(9), at(-0.1), "atlas", 3, false), false, yesNo(false), Start},
			"received, the promotion it came back from": {says(at(-0.5), at(-60), "heracles", 2, true), says(at(9), at(-60), "heracles", 2, true), true, yesNo(false), Start},
			"received, and iolaus promoted meanwhile":   {says(at(-0.5), at(-60), "heracles", 2, true), says(at(9), at(3), "iolaus", 3, false), true, yesNo(true), Release},
			"the same, no word from before":             {nil, says(at(9), at(3), "iolaus", 3, false), true, yesNo(true), Release},
			"another decider's epochs":                  {&Placement{Host: "daedalus", Owner: "atlas", Epoch: 3}, says(at(9), at(4), "atlas", 3, false), false, yesNo(false), Release},
		} {
			st, _, _ := Decide(State{}, Facts{Now: at(-0.5), Internet: true, Decider: true, Placement: c.before, Received: c.received}, "atlas", after)
			for m := 0.0; m <= 3; m += 0.25 {
				st, _, _ = Decide(st, Facts{Now: at(m), Received: c.received}, "atlas", after)
			}
			if !st.Fenced {
				t.Fatalf("%s: not fenced", name)
			}
			f := Facts{Now: at(9), Internet: true, Decider: true, Placement: c.back, Later: []Later{{Host: "iolaus", Answers: true, Holds: c.later}}}
			if next, a, why := Decide(st, f, "atlas", after); a != c.want {
				t.Errorf("%s, the decider's clock %s ahead: %q (%s), want %q", name, skew, a, why, c.want)
			} else if next.Known == nil || next.Known.Epoch != c.back.Epoch {
				t.Errorf("%s: it remembers the new word: %+v", name, next.Known)
			}
		}
	}
}
