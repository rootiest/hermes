// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package sim

// A group's second backup (docs/rollout/second-backup.md), on group C's shape: home prometheus, backup heracles (which decides first), atlas after it. Atlas
// decides a promotion only while heracles cannot act (D1), from a copy no more than CopyLag behind the home or else only when allowed (D2), and
// decides its own failback, straight home.

import (
	"context"
	"fmt"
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
	traced(t, w, w.Serving("gitea") == "prometheus" && w.Owner() == "" && !w.Moved(), "served from home at the end")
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
	traced(t, w, hasLine(w, "043 start gitea on atlas") && hasLine(w, "043 point the target at atlas"), "atlas promotes at 43, with core.sh's timings")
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
	w.CrashIn = 4 // heracles: room, point the target, marker, then dies before it starts gitea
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

// A hold on every decider (docs/rollout/second-backup.md): a person holds group C on heracles, which tells atlas; then heracles is lost, and the home with it.
// Atlas, which can no longer hear heracles, holds as it last heard it: it asks nothing and promotes nothing. Released on atlas, it decides again;
// the hold reset its count of the outage, so its copy reads as behind since the home went down (D2) and it promotes only when allowed.
func TestAHoldOnHeraclesHoldsAtlasWhenHeraclesIsLostWithTheHome(t *testing.T) {
	w := groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	defer w.Close()
	w.Run(180, at(2, func(w *World) { w.Hold("heracles", "moving disks") }), at(5, crash("heracles")), at(10, crash("prometheus")),
		at(120, func(w *World) { w.Release("atlas") }))
	clean(t, w)
	traced(t, w, hasLine(w, "002 hold: atlas takes it"), "atlas took the hold at once")
	traced(t, w, firstLine(w, "ask promote") >= 120, "atlas asks nothing while held, heracles lost")
	traced(t, w, hasLine(w, "120 release: heracles does not take it"), "the release could not reach heracles, and said so")
	traced(t, w, hasLine(w, "123 policy: asked the owner (promote request r1); never automatic"), "released, atlas asks")
	traced(t, w, w.Promotions == 1 && w.Owner() == "atlas", "allowed, atlas promotes")
	untouched(t, w, "heracles")
}

// The same, with atlas cut off from heracles when the hold is written: it does not take it then, but takes it as soon as it hears heracles again,
// before heracles is lost. A release on heracles that atlas misses reaches it the same way.
func TestAHoldAtlasMissedIsTakenWhenItHearsHeracles(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Run(120, at(1, func(w *World) { w.Cut("heracles", "atlas") }), at(2, func(w *World) { w.Hold("heracles", "moving disks") }),
		at(4, func(w *World) { w.Heal("heracles", "atlas") }), at(6, crash("heracles")), at(10, crash("prometheus")))
	clean(t, w)
	traced(t, w, hasLine(w, "002 hold: atlas does not take it"), "atlas, cut off, did not take the hold")
	traced(t, w, hasLine(w, "004 hold: atlas: held on heracles, as heracles says: moving disks"), "atlas took it once it heard heracles")
	traced(t, w, w.Promotions == 0 && !hasLine(w, "ask promote"), "atlas asks nothing, promotes nothing")
	untouched(t, w, "atlas")

	w = groupC(nil)
	defer w.Close()
	w.Run(20, at(2, func(w *World) { w.Hold("heracles", "moving disks") }), at(5, func(w *World) { w.Cut("heracles", "atlas") }),
		at(6, func(w *World) { w.Release("heracles") }), at(9, func(w *World) { w.Heal("heracles", "atlas") }))
	clean(t, w)
	traced(t, w, hasLine(w, "006 release: atlas does not take it"), "atlas missed the release")
	traced(t, w, hasLine(w, "009 hold: atlas: released on heracles"), "and released once it heard heracles")
}

// firstLine is the minute of the first line of the trace containing s, or -1.
func firstLine(w *World, s string) int {
	for _, l := range w.Trace {
		if strings.Contains(l, s) {
			var m int
			fmt.Sscanf(l, "%d", &m)
			return m
		}
	}
	return -1
}

// The first backup dies in its promotion and the home, or the second backup's promotion, comes before it is back: what its plan left is settled only
// while no other host holds the group, and never against it.
func TestTheFirstBackupReturnsToAPromotionItDidNotFinish(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "CRASH: "), "the first backup died in its promotion")
		if hasLine(w, "Prometheus answers, but Gitea needs a look") {
			// atlas has served the group and brought it home since: the first backup's old copy never goes home over it
			traced(t, w, w.Hosts["prometheus"].Copies["gitea"].Version == w.Latest("gitea") && w.KeptAside["gitea"] == 0, "the newest writes are still at home")
			traced(t, w, hasLine(w, "Gitea is back on Prometheus") && !w.Moved(), "after atlas's failback")
			return
		}
		home(t, w)
		traced(t, w, !w.Hosts["heracles"].Copies["gitea"].Running && !w.Hosts["atlas"].Copies["gitea"].Running, "no copy runs on a backup")
	}
	for _, back := range []struct{ home, first int }{{11, 13}, {30, 40}, {60, 45}} {
		everyStep(t, fmt.Sprintf("a crash, prometheus back at %d and heracles at %d,", back.home, back.first), func(k int) (*World, int) {
			w := groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
			w.CrashIn = k
			w.Run(10, at(5, crash("prometheus")))
			left := w.CrashIn
			w.CrashIn = 0
			w.Run(120, at(back.home, restore("prometheus")), at(back.first, restore("heracles")))
			return w, left
		})
	}
}

// The second backup dies in its promotion, the home and the first backup being down, and they are back before or after it. The first, which decides
// again, knows nothing of what the second's plan left: the second settles it itself.
func TestTheSecondBackupReturnsToAPromotionItDidNotFinish(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "CRASH: "), "the second backup died in its promotion")
		home(t, w)
		traced(t, w, !w.Hosts["heracles"].Copies["gitea"].Running && !w.Hosts["atlas"].Copies["gitea"].Running, "no copy runs on a backup")
	}
	for _, back := range []struct{ home, first, second int }{{12, 11, 14}, {16, 12, 14}, {12, 20, 30}} {
		everyStep(t, fmt.Sprintf("a crash, prometheus back at %d, heracles at %d and atlas at %d,", back.home, back.first, back.second), func(k int) (*World, int) {
			w := groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
			w.CrashIn = k
			w.Run(10, at(5, crash("prometheus")), at(5, crash("heracles")))
			left := w.CrashIn
			w.CrashIn = 0
			w.Run(120, at(back.home, restore("prometheus")), at(back.first, restore("heracles")), at(back.second, restore("atlas")))
			return w, left
		})
	}
}

// The first backup promotes and dies before the second hears of it; the second takes the group and brings it home; then the first is back, its marker the only one. Its copy
// is the older one: it is never moved home over the newer data, and the owner is told.
func TestAFirstBackupBackAfterTheGroupWentHomeMovesNothing(t *testing.T) {
	w := groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	defer w.Close()
	w.Run(200, at(5, crash("prometheus")), at(9, func(w *World) { w.Cut("heracles", "atlas") }), at(10, crash("heracles")), at(40, restore("prometheus")),
		at(80, restore("heracles")), at(80, func(w *World) { w.Heal("heracles", "atlas") }))
	clean(t, w)
	traced(t, w, w.Promotions == 2 && w.Failbacks == 1, "heracles promoted, then atlas, which failed back")
	traced(t, w, w.Hosts["prometheus"].Copies["gitea"].Version == w.Latest("gitea") && w.KeptAside["gitea"] == 0, "the newest writes are still at home")
	traced(t, w, hasNote(w, "Gitea needs a look before it moves home"), "told")
	// a person reconciles as told: the first backup watches the home again, and promotes in the next outage
	n := countLines(w, "notify: Gitea needs a look")
	_ = compose{w, "heracles"}.Stop(context.Background(), "gitea")
	if err := os.Remove(filepath.Join(w.deciders[0].steps.Home, w.plans.marker)); err != nil {
		t.Fatal(err)
	}
	w.syncMarker()
	_ = compose{w, "prometheus"}.Up(context.Background(), "gitea")
	w.Run(300, at(290, crash("prometheus")))
	traced(t, w, countLines(w, "notify: Gitea needs a look") == n && w.Promotions == 3 && w.Serving("gitea") == "heracles", "and is done with it")
}

// One provider's network gone with the home and its first backup on it (docs/rollout/failover.md, "The self-fence"): both are cut off from the internet,
// from atlas and from every witness, and still see each other. Atlas may promote; the owner's device still reaches the home.
func providerCut(w *World) {
	for _, h := range []string{"prometheus", "heracles"} {
		w.Hosts[h].Internet = false
		w.Cut(h, "atlas")
		w.Cut(h, "hestia")
	}
}

func providerBack(w *World) {
	for _, h := range []string{"prometheus", "heracles"} {
		w.Hosts[h].Internet = true
		w.Heal(h, "atlas")
		w.Heal(h, "hestia")
	}
}

func providerGroup(c *Config) {
	c.TailnetClient, c.Witnesses = true, []string{"hestia"}
	c.Owner = Always(failover.Allow, 0)
}

func TestTheHomeCutOffWithItsDeciderStopsBeforeALaterBackupServes(t *testing.T) {
	w := groupC(providerGroup)
	w.Run(120, at(5, providerCut), at(60, providerBack))
	clean(t, w)
	traced(t, w, hasLine(w, "007 self-fence") && hasLine(w, "009 start gitea on atlas"), "the home stops at 7, atlas starts at 9")
	traced(t, w, !hasLine(w, "it starts its copies"), "back at 60 with a decider that has not heard of the promotion yet, the home starts nothing")
	home(t, w)
}

func TestTheHomeCutOffWithItsDeciderRunsAgainWhenNothingMoved(t *testing.T) {
	w := groupC(func(c *Config) { providerGroup(c); c.Owner = Always(failover.Reject, time.Minute) })
	w.Run(60, at(5, providerCut), at(30, providerBack))
	clean(t, w)
	traced(t, w, hasLine(w, "007 self-fence") && hasLine(w, "030 self-fence: prometheus is back"), "stopped at 7, started at 30")
	traced(t, w, w.Promotions == 0 && w.Serving("gitea") == "prometheus", "rejected: it never moved")
}

func TestTheHomeKeepsRunningWhenNoLaterBackupCouldPromote(t *testing.T) {
	noInternet := func(w *World) { w.Hosts["prometheus"].Internet, w.Hosts["heracles"].Internet = false, false }
	for name, s := range map[string]struct {
		later []string
		cut   func(*World)
	}{
		"atlas still reaches the home":                   {[]string{"atlas"}, func(w *World) { providerCut(w); w.Heal("prometheus", "atlas") }},
		"the first decider has the internet":             {[]string{"atlas"}, func(w *World) { w.Hosts["prometheus"].Internet = false; w.Cut("prometheus", "atlas") }},
		"no backup after the first, both cut off":        {nil, noInternet},
		"a later one with the internet reaches the home": {[]string{"iolaus", "atlas"}, func(w *World) { noInternet(w); w.Cut("prometheus", "atlas") }},
	} {
		w := groupC(func(c *Config) { providerGroup(c); c.Later = s.later })
		w.Run(60, at(5, s.cut))
		clean(t, w)
		traced(t, w, !hasLine(w, "self-fence") && w.Promotions == 0 && w.Hosts["prometheus"].Copies["gitea"].Running, name+": the home's copies run on")
		w.Close()
	}
}

// The first decider is up and has not taken the group over (a re-homed group, before `hermes failover takeover`): it says so, and the next one decides,
// with the usual timings.
func TestAFirstDeciderThatHasNotTakenTheGroupOverLeavesItToTheNext(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Hosts["heracles"].NotTaken = true
	w.Run(150, at(10, crash("prometheus")), at(70, restore("prometheus")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Failbacks == 1 && hasLine(w, "043 start gitea on atlas"), "atlas promotes on silence and fails back")
	untouched(t, w, "heracles")
	home(t, w)
}

// The first decider's machine is up and its Hermes is not: after ten minutes the next one asks. It cannot be sure, so it acts only when allowed.
func TestAFirstDecidersSilentHermesIsAskedAboutAndNeverActedOnInSilence(t *testing.T) {
	quiet := func(w *World) { w.Hosts["heracles"].NoHermes = true }
	w := groupC(nil)
	defer w.Close()
	w.Run(200, at(5, quiet), at(10, crash("prometheus")))
	clean(t, w)
	traced(t, w, hasLine(w, "018 ask promote r1"), "atlas has seen it silent for 10 minutes at 15, and the home down for 3 at 18")
	traced(t, w, w.Promotions == 0, "never on silence")
	untouched(t, w, "heracles")
	untouched(t, w, "atlas")

	w = groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	defer w.Close()
	w.Run(90, at(5, quiet), at(10, crash("prometheus")), at(30, func(w *World) { w.Hosts["heracles"].NoHermes = false }))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Owner() == "atlas" && hasLine(w, "019 start gitea on atlas"), "allowed: atlas promotes, and keeps the group when heracles's Hermes returns")
	untouched(t, w, "heracles")
}

// The first decider had asked, and its Hermes went away. When it is back its request has long run out: it does not act on it at once, beside the next
// decider that asked meanwhile, but watches the home afresh. Then it is the one that decides.
func TestAFirstDeciderThatComesBackDoesNotActOnAnOldRequest(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	set := func(v bool) func(*World) { return func(w *World) { w.Hosts["heracles"].NoHermes = v } }
	w.Run(100, at(10, crash("prometheus")), at(15, set(true)), at(50, set(false)))
	clean(t, w)
	traced(t, w, hasLine(w, "013 ask promote r1") && hasLine(w, "028 ask promote r2"), "heracles asked at 13, atlas at 28")
	traced(t, w, hasLine(w, "053 ask promote r3") && hasLine(w, "083 start gitea on the backup"), "heracles, back at 50, asks at 53 and promotes at 83")
	traced(t, w, w.Promotions == 1 && w.Owner() == "heracles", "one promotion")
	untouched(t, w, "atlas")
}

// A first decider that sees the internet and answers the home, and does not decide the group: the next one does, and the home, which cannot reach it,
// stops its copies before that one can promote.
func TestTheHomeStopsWhenItsOnlyReachableDeciderDoesNotDecide(t *testing.T) {
	cut := func(w *World) {
		w.Hosts["prometheus"].Internet = false
		w.Cut("prometheus", "atlas")
		w.Cut("prometheus", "hestia")
	}
	back := func(w *World) {
		w.Hosts["prometheus"].Internet = true
		w.Heal("prometheus", "atlas")
		w.Heal("prometheus", "hestia")
	}
	notTaken := func(w *World) { w.Hosts["heracles"].NotTaken = true }
	w := groupC(providerGroup)
	defer w.Close()
	w.Run(120, at(0, notTaken), at(5, cut), at(60, back))
	clean(t, w)
	traced(t, w, hasLine(w, "007 self-fence") && hasLine(w, "009 start gitea on atlas"), "the home stops at 7, atlas starts at 9")
	home(t, w)

	// the takeover is undone while the home is cut off: until then the first decider held the others back, and the home ran on
	w = groupC(providerGroup)
	defer w.Close()
	w.Run(120, at(5, cut), at(20, notTaken), at(60, back))
	clean(t, w)
	traced(t, w, hasLine(w, "022 self-fence") && firstLine(w, "start gitea on atlas") > 22, "the home stops two minutes after the undo, before atlas starts")
	home(t, w)

	// nobody else decides: nothing can be promoted, and the home runs on
	w = groupC(func(c *Config) { providerGroup(c); c.Later = nil })
	defer w.Close()
	w.Run(60, at(0, notTaken), at(5, cut))
	clean(t, w)
	traced(t, w, !hasLine(w, "self-fence") && w.Promotions == 0 && w.Hosts["prometheus"].Copies["gitea"].Running, "one backup that does not decide")
}

// The home cut off with its first decider, then back, whatever the clocks of the two say: it never starts beside atlas's promotion, and starts again when
// nothing moved.
func TestTheSelfFenceDoesNotDependOnTheDecidersClock(t *testing.T) {
	for _, skew := range []time.Duration{-5 * time.Minute, -5 * time.Second, 5 * time.Second, 5 * time.Minute} {
		for _, verb := range []failover.Verb{failover.Allow, failover.Reject} {
			w := groupC(func(c *Config) { providerGroup(c); c.Owner = Always(verb, 0) })
			for _, d := range w.deciders {
				d.skew, d.since = skew, d.since.Add(skew)
			}
			w.Run(120, at(5, providerCut), at(30, providerBack))
			clean(t, w)
			traced(t, w, hasLine(w, "007 self-fence"), "the home stops at 7")
			traced(t, w, hasLine(w, "it starts its copies") == (verb == failover.Reject), fmt.Sprintf("%s, a clock %s ahead", verb, skew))
			home(t, w)
			w.Close()
		}
	}
}

// The Hermes of the only decider the home reaches goes silent: the home, cut off from everything else, stops its copies. With one backup nobody
// promotes until that Hermes is back; with two, the next decider asks after ten minutes.
func TestTheHomeStopsWhenItsDecidersHermesIsSilent(t *testing.T) {
	for _, later := range [][]string{nil, {"atlas"}} {
		w := groupC(func(c *Config) { providerGroup(c); c.Later = later })
		w.Run(120, at(5, func(w *World) {
			w.Hosts["prometheus"].Internet, w.Hosts["heracles"].NoHermes = false, true
			w.Cut("prometheus", "atlas")
			w.Cut("prometheus", "hestia")
		}), at(40, func(w *World) {
			w.Hosts["prometheus"].Internet, w.Hosts["heracles"].NoHermes = true, false
			w.Heal("prometheus", "atlas")
			w.Heal("prometheus", "hestia")
		}))
		clean(t, w)
		traced(t, w, hasLine(w, "007 self-fence"), "the home stops at 7")
		if later != nil {
			traced(t, w, firstLine(w, "start gitea on atlas") >= 15, "atlas, allowed, promotes after ten silent minutes")
		} else {
			traced(t, w, w.Promotions == 0, "nobody promotes")
		}
		home(t, w)
		w.Close()
	}
}
