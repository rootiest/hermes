// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"strings"
	"testing"
	"time"
)

// Group C with atlas as its second decider (docs/rollout/second-backup.md).
func TestTier(t *testing.T) {
	down := []Ahead{{Host: "heracles"}}
	up := []Ahead{{Host: "heracles", CanAct: true}}
	for name, c := range map[string]struct {
		f    TierFacts
		held bool
		why  string
	}{
		"the first decider, at home":                {TierFacts{Self: "heracles", Home: "prometheus", Owner: "prometheus"}, false, ""},
		"the first decider, another backup holds":   {TierFacts{Self: "heracles", Home: "prometheus", Owner: "atlas"}, true, "atlas holds the group"},
		"the second, heracles can act":              {TierFacts{Self: "atlas", Home: "prometheus", Owner: "prometheus", Ahead: up, Internet: true}, true, "heracles can act: it decides"},
		"the second, heracles cannot act":           {TierFacts{Self: "atlas", Home: "prometheus", Owner: "prometheus", Ahead: down, Internet: true}, false, ""},
		"the second, cut off itself":                {TierFacts{Self: "atlas", Home: "prometheus", Owner: "prometheus", Ahead: down}, true, "cut off from the internet"},
		"the second, heracles holds the group":      {TierFacts{Self: "atlas", Home: "prometheus", Owner: "heracles", Ahead: down, Internet: true}, true, "heracles holds the group"},
		"the second, owner not known":               {TierFacts{Self: "atlas", Home: "prometheus", Ahead: down, Internet: true}, false, ""},
		"the second holds it: decides its failback": {TierFacts{Self: "atlas", Home: "prometheus", Owner: "atlas", Promoted: true, Ahead: up}, false, ""},
		"the second, its promotion not ended":       {TierFacts{Self: "atlas", Home: "prometheus", Owner: "atlas", Ahead: up, Internet: true}, false, ""},
		"a drill on the second":                     {TierFacts{Self: "atlas", Home: "prometheus", Owner: "prometheus", Ahead: up, Drill: true}, false, ""},
		"a drill, another backup holds":             {TierFacts{Self: "atlas", Home: "prometheus", Owner: "heracles", Drill: true}, true, "heracles holds the group"},
		"superseded, though promoted":               {TierFacts{Self: "heracles", Home: "prometheus", Owner: "atlas", Promoted: true, Superseded: "atlas"}, true, "superseded by atlas's"},
	} {
		held, ahead, why := Tier(c.f)
		if held != c.held || !strings.Contains(why, c.why) {
			t.Errorf("%s: held %v (%s), want %v (%s)", name, held, why, c.held, c.why)
		}
		if ahead != strings.Contains(why, "can act") {
			t.Errorf("%s: ahead %v (%s)", name, ahead, why)
		}
	}
}

// D2 (docs/rollout/second-backup.md): with AskOnly the promotion is asked, says why, and is not taken on silence; Allow still promotes.
func TestAskOnlyNeverActsOnSilence(t *testing.T) {
	w := newWorld(t)
	var asked []Ask
	rec := &recorder{world: w, asks: &asked}
	c := Config{Group: "C", Home: "Prometheus", Backup: "Atlas", What: "Gitea", Request: time.Minute, Approve: 2 * time.Minute}
	o := Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy, AskOnly: "its copy is 47 min old"}
	s := State{}
	for i := 0; i < 90; i++ {
		s = Step(c, s, o, w.now, rec)
		w.min(1)
	}
	expect(t, "never promoted on silence", w.promotes, 0)
	expect(t, "asked", len(asked) > 0, true)
	expect(t, "the request says why", asked[0].Body, "Prometheus has been unreachable for 1 min (all 3 checks agree). Atlas can take over Gitea, but its copy is "+
		"47 min old: it will not act on its own. Allow it? Request id1.")
	w.extra = append(w.extra, Answer{ID: s.Promote.ID, Verb: Allow, At: w.now})
	s = Step(c, s, o, w.now, rec)
	expect(t, "allowed: promoted", w.promotes, 1)
}
