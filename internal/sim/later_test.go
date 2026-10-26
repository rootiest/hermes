// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package sim

// A group's second backup (docs/m4g.md), on group C's shape: home prometheus, backup heracles (which decides first), atlas after it. Atlas
// decides a promotion only while heracles cannot act (D1), from a copy no more than CopyLag behind the home or else only when allowed (D2), and
// decides its own failback, straight home.

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
)

func groupC(mod func(*Config)) *World {
	c := Config{Home: "prometheus", Backup: "heracles", Later: []string{"atlas"}, Services: []string{"gitea"},
		Policy: failover.Config{Group: "c", Home: "Prometheus", Backup: "Heracles", What: "Gitea"}}
	if mod != nil {
		mod(&c)
	}
	return New(c)
}

// untouched checks that a backup's copy never ran.
func untouched(t *testing.T, w *World, host string) {
	t.Helper()
	traced(t, w, !w.Hosts[host].Copies["gitea"].Running && !hasLine(w, "gitea on "+host), host+"'s copy is never started")
}

// home checks that the group ends at home with every write.
func home(t *testing.T, w *World) {
	t.Helper()
	traced(t, w, w.Serving("gitea") == "prometheus" && w.Owner() == "" && !w.Pinned, "served from home at the end")
	traced(t, w, w.Hosts["prometheus"].Copies["gitea"].Version == w.Latest("gitea"), "the writes made elsewhere came home")
}

// Scenario 8: a second backup changes nothing in the one-backup scenarios, to the line, except where the first decider cannot act: then it is the
// second's (below).
func TestALaterBackupChangesNoOneBackupScenario(t *testing.T) {
	type scenario struct {
		minutes int
		events  []Event
		mod     func(*Config)
	}
	allow := func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) }
	isolate := func(w *World) { w.Hosts["atlas"].Internet = false; w.Cut("atlas", "heracles"); w.Cut("atlas", Client) }
	heal := func(w *World) { w.Hosts["atlas"].Internet = true; w.Heal("atlas", "heracles"); w.Heal("atlas", Client) }
	for name, s := range map[string]scenario{
		"crash, silence, failback": {120, []Event{at(10, crash("atlas")), at(60, restore("atlas"))}, nil},
		"reject holds":             {240, []Event{at(5, crash("atlas"))}, func(c *Config) { c.Owner = Always(failover.Reject, time.Minute) }},
		"partition then heal":      {80, []Event{at(5, isolate), at(60, heal)}, func(c *Config) { c.TailnetClient = true }},
		"split tailnet":            {120, []Event{at(5, split)}, func(c *Config) { c.TailnetClient, c.Witnesses = true, []string{"hestia"}; allow(c) }},
		"allow at once":            {20, []Event{at(5, crash("atlas"))}, func(c *Config) { c.Owner = Always(failover.Allow, 2*time.Minute) }},
	} {
		one := groupA(s.mod)
		one.Run(s.minutes, s.events...)
		two := groupA(func(c *Config) {
			if s.mod != nil {
				s.mod(c)
			}
			c.Later = []string{"iolaus"}
		})
		two.Run(s.minutes, s.events...)
		clean(t, two)
		if !reflect.DeepEqual(one.Trace, two.Trace) {
			t.Errorf("%s: the trace changed with a later backup:\none:\n%s\ntwo:\n%s", name, strings.Join(one.Trace, "\n"), strings.Join(two.Trace, "\n"))
		}
		if c := two.Hosts["iolaus"].Copies["gitea"]; c.Running {
			t.Errorf("%s: the later backup's copy runs", name)
		}
		one.Close()
		two.Close()
	}
}

// Scenario 1: the home and its first backup down at once. Atlas, seeing heracles unable to act, asks, promotes on silence (its copy is current),
// and fails back straight home when prometheus returns.
func TestTheHomeAndFirstBackupDownAtlasTakesOverAndFailsBackHome(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Run(150, at(10, crash("prometheus")), at(10, crash("heracles")), at(70, restore("prometheus")))
	clean(t, w)
	// down at 10, asked at 13, promoted 30 min later; prometheus back at 70, asked at 75, home 30 min later
	traced(t, w, hasLine(w, "043 start gitea on atlas") && hasLine(w, "043 pin the pool to atlas"), "atlas promotes at 43, with core.sh's timings")
	traced(t, w, hasLine(w, "070 fence: prometheus stops its copy of gitea"), "prometheus, back, sees atlas holds the group and stops its copy")
	traced(t, w, w.Promotions == 1 && w.Failbacks == 1 && hasLine(w, "105 start gitea at home"), "failed back at 105, from atlas")
	untouched(t, w, "heracles")
	home(t, w)
}

// Scenario 2: the decider lost first, then the home. The same: atlas decides once heracles cannot act.
func TestTheDeciderLostWithTheHomeAtlasDecides(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Run(150, at(5, crash("heracles")), at(10, crash("prometheus")), at(70, restore("prometheus")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Failbacks == 1 && hasLine(w, "043 start gitea on atlas"), "atlas promotes and fails back")
	untouched(t, w, "heracles")
	home(t, w)
}

// Scenario 3, before atlas promotes: heracles returns first and decides, as it would alone; atlas, which had asked, stands down.
func TestTheFirstBackupReturningBeforeAtlasPromotesTakesTheGroup(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Run(90, at(5, crash("prometheus")), at(5, crash("heracles")), at(20, restore("heracles")))
	clean(t, w)
	traced(t, w, hasLine(w, "008 ask promote r1"), "atlas asked at 8")
	traced(t, w, w.Promotions == 1 && hasLine(w, "053 start gitea on the backup") && w.Owner() == "heracles", "heracles, back at 20, promotes at 53")
	untouched(t, w, "atlas")
}

// Scenario 3, after atlas promotes: the group stays on atlas (a move costs more than it gains), heracles is held while atlas holds it, and atlas
// fails back straight home.
func TestTheFirstBackupReturningAfterAtlasPromotedStaysHeld(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Run(170, at(5, crash("prometheus")), at(5, crash("heracles")), at(60, restore("heracles")), at(90, restore("prometheus")))
	clean(t, w)
	traced(t, w, hasLine(w, "038 start gitea on atlas"), "atlas promoted at 38")
	traced(t, w, w.Promotions == 1 && w.Failbacks == 1, "one promotion, one failback")
	traced(t, w, countLines(w, "ask promote") == countLines(w, "ask promote r1 "), "heracles, back, asks nothing: atlas holds the group (every promotion request is atlas's)")
	untouched(t, w, "heracles")
	home(t, w)
}

// Scenario 4: a partition that hides heracles from atlas but not from a witness: heracles can act as far as atlas can tell, so only heracles
// promotes.
func TestAPartitionBetweenTheBackupsLeavesItToTheFirst(t *testing.T) {
	w := groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute); c.Witnesses = []string{"hestia"} })
	defer w.Close()
	w.Run(40, at(2, func(w *World) { w.Cut("heracles", "atlas") }), at(5, crash("prometheus")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Owner() == "heracles" && w.Serving("gitea") == "heracles", "heracles promotes")
	traced(t, w, countLines(w, "ask promote") == countLines(w, "ask promote r1 "), "atlas asks nothing: hestia still reaches heracles")
	untouched(t, w, "atlas")
}

// Scenario 5: heracles promoted, then down. Atlas never promotes over it: heracles holds the newest writes, which atlas lacks. The group is down
// until heracles or the home returns.
func TestAtlasNeverPromotesOverAPromotedFirstBackup(t *testing.T) {
	w := groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	defer w.Close()
	w.Run(120, at(5, crash("prometheus")), at(20, crash("heracles")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Owner() == "heracles" && w.Serving("gitea") == "", "heracles promoted, then went down: nothing serves")
	traced(t, w, countLines(w, "ask promote") == countLines(w, "ask promote r1 "), "atlas never asks: heracles holds the group")
	untouched(t, w, "atlas")
}

// Scenario 7: heracles has no room. It is up and decides (it refuses, and says so); atlas does not take a refusal for an inability to act.
func TestNoRoomOnTheFirstBackupIsNotAtlassTurn(t *testing.T) {
	w := groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute); c.BackupCapacity = -1 })
	defer w.Close()
	w.Hosts["heracles"].Capacity = 0
	w.Run(60, at(5, crash("prometheus")))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && hasNote(w, "Heracles failover blocked"), "heracles refuses, and says so")
	untouched(t, w, "atlas")
}

// D2: atlas's copy is far behind the home when it goes down (atlas could not be sent the home's data). It asks, says how far behind, and does
// not act on silence; allowed, it promotes, and the writes it lacks stay on the home's disk.
func TestALaggingCopyIsPromotedOnlyWhenAllowed(t *testing.T) {
	behind := func(w *World) { w.Cut("prometheus", "atlas") }
	both := func(w *World) { w.Hosts["prometheus"].Up, w.Hosts["heracles"].Up = false, false }
	w := groupC(nil)
	defer w.Close()
	w.Run(200, at(1, behind), at(45, both))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && w.Serving("gitea") == "", "never on silence")
	traced(t, w, hasLine(w, "never automatic: its copy is 45 min behind"), "the request says why")

	w = groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	defer w.Close()
	w.Run(60, at(1, behind), at(45, both))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Owner() == "atlas" && w.Serving("gitea") == "atlas", "allowed: atlas promotes")
	traced(t, w, w.Unreplicated["gitea"] == 44, "the 44 writes atlas never had stay on prometheus's disk")
}

// Scenario 6, the race of D3: atlas cannot reach heracles (and no witness can), so it takes heracles as unable to act. Heracles promotes, setting
// its marker, and dies before starting its copy; atlas, allowed later, promotes too, and serves. Heracles comes back: atlas's promotion is the
// newer, so heracles's fence marks its marker superseded and fails the promotion plan its crash left running. When the home returns and atlas
// fails back, the superseded marker makes no owner of heracles: the home serves and its fence never stops it.
func TestTheRaceOfTwoPromotionsTheNewerWinsAndTheOlderIsSuperseded(t *testing.T) {
	answer := func(a failover.Ask, _ time.Time) *Answer {
		if strings.Contains(a.Body, "Atlas will") {
			return &Answer{Verb: failover.Allow, After: 5 * time.Minute}
		}
		return &Answer{Verb: failover.Allow, After: time.Minute}
	}
	w := groupC(func(c *Config) { c.Owner = answer })
	defer w.Close()
	w.CrashIn = 4 // heracles: room, pin, marker, then dies before it starts gitea
	w.Run(150, at(2, func(w *World) { w.Cut("heracles", "atlas") }), at(5, crash("prometheus")),
		at(30, func(w *World) { w.Heal("heracles", "atlas"); w.Hosts["heracles"].Up = true }), at(60, restore("prometheus")))
	clean(t, w)
	traced(t, w, hasLine(w, "CRASH: the decider dies before start docker/gitea") && hasLine(w, "013 start gitea on atlas"), "heracles died half-way, atlas promoted at 13")
	traced(t, w, hasLine(w, "030 fence: heracles's promotion is superseded by atlas's"), "heracles, back, is superseded")
	traced(t, w, hasNote(w, "heracles's promotion was superseded by atlas's"), "and says so")
	traced(t, w, w.Failbacks == 1 && countLines(w, "fence: prometheus stops") == 1, "atlas fails back; the home's fence stops the home only while atlas holds the group, never after")
	untouched(t, w, "heracles")
	home(t, w)
	b, _ := os.ReadFile(filepath.Join(w.deciders[0].steps.Home, w.plans.marker))
	if !strings.Contains(string(b), "superseded by atlas") {
		t.Errorf("heracles's marker stays, superseded, for a person: %q", b)
	}
}
