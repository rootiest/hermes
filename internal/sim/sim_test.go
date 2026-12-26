// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package sim

// The scenarios of design.md section 11, on group A's shape (home atlas, backup heracles, which also decides). Every one checks the invariants after
// every minute; each also checks what it is about.

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
)

var services = []string{"gitea", "vaultwarden"}

// TestMain keeps every world's files in one directory, removed at the end.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "hermes-sim-")
	if err != nil {
		panic(err)
	}
	TempRoot = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func groupA(mod func(*Config)) *World {
	c := Config{Home: "atlas", Backup: "heracles", Services: services, Policy: failover.Config{Group: "a", Home: "Atlas", Backup: "Heracles", What: "Gitea"}}
	if mod != nil {
		mod(&c)
	}
	return New(c)
}

func at(m int, do func(*World)) Event { return Event{At: m, Do: do} }

func crash(h string) func(*World)   { return func(w *World) { w.Hosts[h].Up = false } }
func restore(h string) func(*World) { return func(w *World) { w.Hosts[h].Up = true } }

// clean fails the test on any broken invariant, with the trace.
func clean(t *testing.T, w *World) {
	t.Helper()
	if len(w.Violations) > 0 {
		t.Errorf("invariants broken: %v\n%s", w.Violations, strings.Join(w.Trace, "\n"))
	}
}

func traced(t *testing.T, w *World, ok bool, what string) {
	t.Helper()
	if !ok {
		t.Errorf("%s\n%s", what, strings.Join(w.Trace, "\n"))
	}
}

func TestOwnerCrashSilenceThenFailback(t *testing.T) {
	w := groupA(nil)
	w.Run(120, at(10, crash("atlas")), at(60, restore("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Failbacks == 1, "promoted and failed back once")
	traced(t, w, w.Serving("gitea") == "atlas" && !w.Moved() && !w.Marker, "served from home at the end")
	for _, s := range services {
		traced(t, w, w.Hosts["atlas"].Copies[s].Version == w.Latest(s), s+": the writes on the backup came home")
	}
	// down at 10, asked at 13, promoted 30 min later; healthy at 60, asked at 65, back 30 min later
	traced(t, w, hasLine(w, "043 start gitea on the backup") && hasLine(w, "095 start gitea at home"), "the timings of core.sh")
}

func TestAllowPromotesAtOnce(t *testing.T) {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, 2*time.Minute) })
	w.Run(20, at(5, crash("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && hasLine(w, "010 start gitea on the backup"), "asked at 8, allowed at 10")
	traced(t, w, w.Serving("gitea") == "heracles", "the backup serves")
}

func TestRejectHolds(t *testing.T) {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Reject, time.Minute) })
	w.Run(240, at(5, crash("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && w.Serving("gitea") == "", "held: nothing serves, nothing moves")
	traced(t, w, countLines(w, "(held true)") >= 3, "asked again every hour")
}

func TestAHungHomeIsNotDown(t *testing.T) {
	w := groupA(nil)
	w.Run(120, at(5, func(w *World) { w.Hosts["atlas"].Hung = true }))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && countLines(w, "ask ") == 0, "it still answers tailscale ping: not all three checks agree")
}

func TestTheHomeLosingOnlyTheInternetIsNotDown(t *testing.T) {
	w := groupA(nil)
	w.Run(120, at(5, func(w *World) { w.Hosts["atlas"].Internet = false }))
	clean(t, w)
	traced(t, w, w.Promotions == 0, "the tailnet still reaches it")
	traced(t, w, !hasLine(w, "self-fence"), "and it still sees its decider: it does not stop its copies")
}

func TestPartitionThenHealIsFenced(t *testing.T) {
	isolate := func(w *World) { w.Hosts["atlas"].Internet = false; w.Cut("atlas", "heracles"); w.Cut("atlas", Client) }
	heal := func(w *World) { w.Hosts["atlas"].Internet = true; w.Heal("atlas", "heracles"); w.Heal("atlas", Client) }
	w := groupA(func(c *Config) { c.TailnetClient = true })
	w.Run(80, at(5, isolate), at(60, heal))
	clean(t, w)
	traced(t, w, w.Promotions == 1, "promoted while atlas was cut off")
	traced(t, w, hasLine(w, "007 self-fence: atlas stops its copies: cut off for 2m0s: it has seen neither the internet nor its decider"), "atlas stops its own copies before the promotion")
	traced(t, w, !hasLine(w, "starts its copies"), "and at the heal it sees the group moved: it stays stopped")
	traced(t, w, !w.Hosts["atlas"].Copies["gitea"].Running && w.Serving("gitea") == "heracles", "until failback")
}

// The check of "never two writers" works: without fencing the same heal gives two.
func TestWithoutFencingTheHealGivesTwoWriters(t *testing.T) {
	isolate := func(w *World) { w.Hosts["atlas"].Internet = false; w.Cut("atlas", "heracles"); w.Cut("atlas", Client) }
	heal := func(w *World) { w.Hosts["atlas"].Internet = true; w.Heal("atlas", "heracles"); w.Heal("atlas", Client) }
	w := groupA(func(c *Config) { c.TailnetClient = true; c.NoFencing = true; c.NoSelfFence = true })
	w.Run(80, at(5, isolate), at(60, heal))
	traced(t, w, violated(w, "never two writers"), "two writers must be caught")
}

func TestTheDeciderLostThenTheHomeNothingMoves(t *testing.T) {
	w := groupA(nil)
	w.Run(180, at(5, crash("heracles")), at(10, crash("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && w.Epoch == 1, "no decider, no decision (a second decider is M4g)")
}

func TestABlindDeciderNeverPromotes(t *testing.T) {
	w := groupA(nil)
	w.Run(120, at(1, func(w *World) { w.WitnessesDown = true }), at(5, crash("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 0, "no witness answers: never all three checks")
	traced(t, w, hasNote(w, "Heracles watcher is blind"), "and it says so")
}

func TestNoRoomRefusesBeforeAnythingChanges(t *testing.T) {
	w := groupA(func(c *Config) { c.BackupCapacity = -1 })
	w.Hosts["heracles"].Capacity = 1 // room for one of two
	w.Run(60, at(5, crash("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && !w.Moved() && !w.Marker, "nothing pointed, marked or started")
	traced(t, w, !w.Hosts["heracles"].Copies["gitea"].Running && hasNote(w, "Heracles failover blocked"), "refused and reported")
	// room is made: it promotes at its next try, within one backoff (failed tries back off to every 15 min, hermes #94)
	traced(t, w, countNotes(w, "Heracles failover blocked") == 1, "the same refusal is said once, not every run")
	w.Hosts["heracles"].Capacity = 2
	w.Run(76)
	clean(t, w)
	traced(t, w, w.Promotions == 1, "promoted once there is room, within 15 min")
}

func TestBothDownThenTheBackupReturns(t *testing.T) {
	w := groupA(nil)
	w.Run(90, at(5, crash("atlas")), at(5, crash("heracles")), at(20, restore("heracles")))
	clean(t, w)
	// heracles comes back at 20 with atlas still down: asked at 23, promoted at 53
	traced(t, w, w.Promotions == 1 && hasLine(w, "053 start gitea on the backup"), "the backup takes over when it returns")
}

func TestTheDeciderDiesMidPromotion(t *testing.T) {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	w.CrashIn = 4 // room, point the target, marker, then dies before starting the first service
	w.Run(30, at(5, crash("atlas")), at(15, restore("heracles")))
	clean(t, w)
	traced(t, w, hasLine(w, "CRASH: the decider dies before start docker/gitea"), "it died half-way")
	traced(t, w, w.Promotions == 1 && w.Serving("gitea") == "heracles" && w.Epoch == 2, "back at 15, it finishes the promotion (one epoch, not two)")
}

func TestTheDeciderDiesMidFailback(t *testing.T) {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	w.Run(18, at(5, crash("atlas")), at(15, restore("atlas")))
	w.CrashIn = 4 // stops its two copies, opens the lending window, then dies before asking atlas: a restart loses the window, which is opened again
	w.Run(60, at(40, restore("heracles")))
	clean(t, w)
	traced(t, w, hasLine(w, "CRASH: the decider dies before ask atlas to receive group a's data"), "it died half-way")
	traced(t, w, w.Failbacks == 1 && w.Serving("gitea") == "atlas", "back at 40, it finishes the failback")
	traced(t, w, w.Hosts["atlas"].Copies["gitea"].Version == w.Latest("gitea"), "nothing lost")
}

// The split tailnet (docs/rollout/failover.md, M4d): the home cut from the internet and from its backup, but still reached over the tailnet by the owner's
// device. Without the second opinion and the self-fence it gives two writers.
func split(w *World) { w.Hosts["atlas"].Internet = false; w.Cut("atlas", "heracles") }

func TestASplitTailnetWithoutTheNewFencesGivesTwoWriters(t *testing.T) {
	w := groupA(func(c *Config) {
		c.TailnetClient = true
		c.NoSelfFence = true
		c.Owner = Always(failover.Allow, time.Minute)
	})
	w.Run(120, at(5, split))
	traced(t, w, violated(w, "never two writers"), "the gap as it is in the bash design")
}

func TestASplitTailnetIsCaughtByTheSecondOpinion(t *testing.T) {
	w := groupA(func(c *Config) {
		c.TailnetClient, c.NoSelfFence, c.Witnesses = true, true, []string{"hestia", "iolaus", "prometheus"}
		c.Owner = Always(failover.Allow, time.Minute)
	})
	w.Run(120, at(5, split))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && countLines(w, "ask ") == 0, "hestia still reaches atlas: it is not down")
}

func TestASplitTailnetIsCaughtByTheSelfFence(t *testing.T) {
	// the witnesses are cut off from atlas too: only the owner's device reaches it, and Allow comes at the earliest
	w := groupA(func(c *Config) {
		c.TailnetClient, c.Witnesses = true, []string{"hestia"}
		c.Owner = Always(failover.Allow, 0)
	})
	w.Run(120, at(5, split), at(5, func(w *World) { w.Cut("atlas", "hestia") }), at(60, func(w *World) {
		w.Hosts["atlas"].Internet = true
		w.Heal("atlas", "heracles")
	}))
	clean(t, w)
	traced(t, w, hasLine(w, "007 self-fence") && w.Promotions == 1 && hasLine(w, "009 start gitea on the backup"), "atlas stops at 7, the backup starts at 9")
	// the device's writes at 5 and 6 never reached the backup (the link was cut): they stay on atlas's disk, and failback keeps them aside
	traced(t, w, w.Unreplicated["gitea"] == 2, "two writes were on atlas only")
	traced(t, w, w.Failbacks == 1 && w.KeptAside["gitea"] > 0, "failback kept atlas's copy aside before moving the backup's data home")
}

func TestABlipOfTheWholeNetworkRestartsTheHome(t *testing.T) {
	cutAll := func(w *World) { w.Hosts["atlas"].Internet = false; w.Cut("atlas", "heracles"); w.Cut("atlas", Client) }
	back := func(w *World) { w.Hosts["atlas"].Internet = true; w.Heal("atlas", "heracles"); w.Heal("atlas", Client) }
	w := groupA(func(c *Config) { c.Owner = Always(failover.Reject, time.Minute) })
	w.Run(30, at(5, cutAll), at(12, func(w *World) { w.Heal("atlas", "heracles"); w.Heal("atlas", Client) }), at(20, back))
	clean(t, w)
	traced(t, w, hasLine(w, "007 self-fence") && hasLine(w, "012 self-fence: atlas is back"), "stopped at 7, started again at 12 (its decider says the group did not move; the internet is still out)")
	traced(t, w, w.Promotions == 0 && w.Serving("gitea") == "atlas", "rejected: it never moved, and atlas serves again")
}

func TestTheHomeLosingTheInternetAndALostDeciderStopsOnlyTheHome(t *testing.T) {
	w := groupA(nil)
	w.Run(40, at(5, crash("heracles")), at(6, func(w *World) { w.Hosts["atlas"].Internet = false }), at(30, func(w *World) { w.Hosts["atlas"].Internet = true }))
	clean(t, w)
	traced(t, w, hasLine(w, "008 self-fence") && hasLine(w, "030 self-fence: atlas is back"), "no internet and no decider: stopped; the internet back and the target not moved: started")
	traced(t, w, w.Promotions == 0, "nobody promoted (the decider is down)")
}

func TestTheSimulatorIsDeterministic(t *testing.T) {
	run := func() []string {
		w := groupA(func(c *Config) { c.TailnetClient = true })
		w.Run(120, at(10, crash("atlas")), at(60, restore("atlas")))
		return w.Trace
	}
	if a, b := run(), run(); !reflect.DeepEqual(a, b) {
		t.Error("two runs of one scenario differ")
	}
}

func TestTheChecksOfAHumanDecisionAndBlindness(t *testing.T) {
	// a promotion nobody allowed, while the home serves: both invariants catch it
	w := groupA(nil)
	(&effects{w, w.deciders[0]}).Promote()
	traced(t, w, violated(w, "a human decides") && violated(w, "never act blind"), "caught")
}

func hasLine(w *World, s string) bool { return countLines(w, s) > 0 }

func countLines(w *World, s string) int {
	n := 0
	for _, l := range w.Trace {
		if strings.Contains(l, s) {
			n++
		}
	}
	return n
}

func hasNote(w *World, s string) bool {
	for _, n := range w.Notes {
		if n == s {
			return true
		}
	}
	return false
}

func violated(w *World, inv string) bool {
	for _, v := range w.Violations {
		if v.Invariant == inv {
			return true
		}
	}
	return false
}

func TestTheChecksOfTheData(t *testing.T) {
	w := groupA(nil)
	w.Run(3)
	w.Hosts["atlas"].Copies["gitea"].Version = 1 // the newest write is gone from every copy
	w.Hosts["heracles"].Copies["gitea"].Version = 1
	w.check()
	traced(t, w, violated(w, "never lose the last good copy"), "a lost write is caught")
	w = groupA(nil)
	w.Run(3)
	w.Hosts["atlas"].Copies["gitea"].Version = 1 // the serving copy is stale; the backup still has the newest
	w.Run(4)
	traced(t, w, violated(w, "never lose the last good copy"), "a write on stale data is caught")
}

func TestAHomeBackOnTheInternetStaysStoppedWhenTheTargetMoved(t *testing.T) {
	w := groupA(func(c *Config) { c.TailnetClient = true; c.Owner = Always(failover.Allow, time.Minute) })
	// split; promoted at 9; atlas's internet returns at 30 but the tailnet to heracles stays cut
	w.Run(60, at(5, split), at(30, func(w *World) { w.Hosts["atlas"].Internet = true }))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Moved(), "promoted")
	traced(t, w, !hasLine(w, "atlas is back") && !w.Hosts["atlas"].Copies["gitea"].Running, "the target says the group moved: atlas stays stopped")
}

func TestAWitnessTheDeciderCannotReachIsNoOpinion(t *testing.T) {
	w := groupA(func(c *Config) {
		c.Witnesses = []string{"hestia"}
		c.Owner = Always(failover.Allow, time.Minute)
	})
	w.Run(30, at(1, func(w *World) { w.Cut("hestia", "heracles") }), at(5, split))
	clean(t, w)
	traced(t, w, w.Promotions == 1, "hestia still reaches atlas, but heracles cannot ask it: atlas counts as down")
}

func countNotes(w *World, s string) int {
	n := 0
	for _, x := range w.Notes {
		if x == s {
			n++
		}
	}
	return n
}

func TestAHomeThatRebootsCutOffStopsAtOnce(t *testing.T) {
	// atlas goes down, the backup is promoted, and atlas returns without the internet and without its decider: Docker starts its copies, the owner's
	// device reaches them, and the time it was off counts as cut off
	w := groupA(func(c *Config) { c.TailnetClient = true; c.Owner = Always(failover.Allow, 0) })
	w.Run(60, at(5, crash("atlas")), at(20, split), at(20, restore("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && hasLine(w, "020 self-fence"), "stopped as it returns")
}

func TestACopyStartedWhileTheHomeIsCutOffIsStoppedAgain(t *testing.T) {
	w := groupA(func(c *Config) { c.TailnetClient = true; c.Owner = Always(failover.Allow, 0) })
	w.Run(60, at(5, split), at(20, func(w *World) { w.Hosts["atlas"].Copies["gitea"].Running = true }))
	clean(t, w)
}

// The home has taken its data back and serves, the decider dies before it ends the failback, and the home is cut off meanwhile.
func TestAHomeCutOffAtTheEndOfItsFailbackServesAgain(t *testing.T) {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	w.Run(18, at(5, crash("atlas")), at(15, restore("atlas")))
	w.CrashIn = 5 // after the home's receive, before the checks at home
	w.Run(80, at(25, split), at(40, func(w *World) { w.Hosts["atlas"].Internet = true; w.Heal("atlas", "heracles") }), at(45, restore("heracles")))
	clean(t, w)
	traced(t, w, hasLine(w, "self-fence: atlas stops"), "it stopped")
	traced(t, w, w.Serving("gitea") == "atlas" && w.Failbacks == 1, "and serves again, the failback ended")
}

// What an outage of the home's whole network costs, with an owner who does not answer.
func TestAnOutageOfTheHomesNetwork(t *testing.T) {
	cut := func(w *World) { split(w); w.Cut("atlas", Client) }
	back := func(w *World) { w.Hosts["atlas"].Internet = true; w.Heal("atlas", "heracles"); w.Heal("atlas", Client) }
	for minutes, stops := range map[int]bool{1: false, 3: true, 30: true} {
		w := groupA(func(c *Config) { c.TailnetClient = true })
		w.Run(60, at(5, cut), at(5+minutes, back))
		clean(t, w)
		traced(t, w, hasLine(w, "007 self-fence: atlas stops") == stops, "stopped after 2 minutes, not before")
		traced(t, w, hasLine(w, "self-fence: atlas is back") == stops, "started as the network returns")
		traced(t, w, w.Promotions == 0 && w.Serving("gitea") == "atlas", "never moved, and atlas serves")
		w.Close()
	}
}

// The home and its only backup lose the internet together (one provider's outage): no one else decides, so nothing can move.
func TestAnOutageOfTheProviderOfBoth(t *testing.T) {
	both := func(on bool) func(*World) {
		return func(w *World) { w.Hosts["atlas"].Internet, w.Hosts["heracles"].Internet = on, on }
	}
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, 0) })
	w.Run(60, at(5, both(false)), at(35, both(true)))
	clean(t, w)
	traced(t, w, !hasLine(w, "self-fence") && w.Promotions == 0, "they see each other: the copies run on")
	w = groupA(func(c *Config) { c.Owner = Always(failover.Allow, 0) })
	w.Run(60, at(5, both(false)), at(5, split), at(35, both(true)), at(35, func(w *World) { w.Heal("atlas", "heracles") }))
	clean(t, w)
	traced(t, w, hasLine(w, "007 self-fence") && hasLine(w, "035 self-fence: atlas is back") && w.Promotions == 0, "they do not: stopped, and started when the network returns")
}

func TestDNSAloneFailingStopsNothing(t *testing.T) {
	w := groupA(nil)
	w.Run(60, at(5, func(w *World) { w.DNSDown = true }))
	clean(t, w)
	traced(t, w, !hasLine(w, "self-fence") && w.Promotions == 0, "the home sees the internet by address, and its decider")
}
