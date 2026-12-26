// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package sim

// A failure or a crash before every step of the real plans (plans.go): the invariants hold every minute, and the group ends where it should with
// nothing lost. The policy tries again a minute after a plan that failed; a crashed decider resumes its plan from the record when it is back.

import (
	"fmt"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
)

// promoted runs a promotion of group A with the owner allowing at once (atlas down at 5): asked at 8, allowed at 9.
func promoted(mod func(*World), events ...Event) *World {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	mod(w)
	w.Run(40, append(events, at(5, crash("atlas")))...)
	return w
}

// everyStep runs scenario with k = 1, 2, ... until the injection is not used up (the plan has fewer steps), and returns how many it ran.
func everyStep(t *testing.T, what string, scenario func(k int) (w *World, left int)) {
	t.Helper()
	for k := 1; ; k++ {
		w, left := scenario(k)
		if left > 0 {
			if k < 3 {
				t.Fatalf("%s: the plan has fewer than 3 steps?", what)
			}
			return
		}
		t.Run(fmt.Sprintf("%s before step %d", what, k), func(t *testing.T) { check(t, w) })
		w.Close()
	}
}

var check func(*testing.T, *World)

func TestAFailureAtEveryStepOfThePromotion(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "FAIL: "), "the failure happened")
		traced(t, w, w.Promotions == 1 && w.Serving("gitea") == "heracles" && w.Serving("vaultwarden") == "heracles" && w.Moved() && w.Marker,
			"tried again a minute later, and promoted")
	}
	everyStep(t, "a failure", func(k int) (*World, int) {
		w := promoted(func(w *World) { w.FailIn = k })
		return w, w.FailIn
	})
}

// The undo of a failed promotion fails too (Cloudflare or Docker, for a moment): the next try finishes it, and the group is promoted without anyone.
func TestAFailedUndoOfThePromotionIsFinished(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "FAIL: "), "the failure happened")
		traced(t, w, w.Promotions == 1 && w.Serving("gitea") == "heracles" && w.Serving("vaultwarden") == "heracles" && w.Moved() && w.Marker,
			"tried again, and promoted")
	}
	for _, undos := range []int{1, 2} {
		everyStep(t, fmt.Sprintf("a failure, with %d of its undo", undos), func(k int) (*World, int) {
			w := promoted(func(w *World) { w.FailIn, w.FailUndo = k, undos })
			return w, w.FailIn
		})
	}
}

func TestACrashAtEveryStepOfThePromotion(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "CRASH: "), "the decider died")
		traced(t, w, w.Promotions == 1 && w.Serving("gitea") == "heracles" && w.Epoch == 2, "back at 20, it finished the promotion: one epoch")
	}
	everyStep(t, "a crash", func(k int) (*World, int) {
		w := promoted(func(w *World) { w.CrashIn = k }, at(20, restore("heracles")))
		return w, w.CrashIn
	})
}

// everyUndo runs scenario with a failure at every step and a crash in every undo that follows it, by turns before it did anything and once it was done.
func everyUndo(t *testing.T, what string, scenario func(fail, undo int, done bool) *World) {
	t.Helper()
	ran := 0
	for fail := 1; ; fail++ {
		failed := false
		for undo := 1; ; undo++ {
			done := (fail+undo)%2 == 0
			w := scenario(fail, undo, done)
			failed = w.FailIn == 0
			if !failed || w.CrashUndo > 0 {
				w.Close()
				break
			}
			ran++
			t.Run(fmt.Sprintf("%s: step %d fails, a crash in undo %d, done %v", what, fail, undo, done), func(t *testing.T) { check(t, w) })
			w.Close()
		}
		if !failed {
			break
		}
	}
	if ran < 3 {
		t.Errorf("%s: %d crashes only", what, ran)
	}
}

// The decider dies while it undoes a promotion that failed. Back while the home is still down, it finishes the undo and promotes afresh, or goes on with
// the promotion when a copy has run; back after the home, the group is the home's again. One host serves, and nothing is lost.
func TestACrashInEveryUndoOfThePromotion(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "CRASH: "), "the decider died")
		traced(t, w, w.Promotions == 1 && w.Serving("gitea") == "heracles" && w.Serving("vaultwarden") == "heracles" && w.Moved() && w.Marker, "promoted")
	}
	everyUndo(t, "promotion", func(fail, undo int, done bool) *World {
		return promoted(func(w *World) { w.FailIn, w.CrashUndo, w.UndoDone = fail, undo, done }, at(20, restore("heracles")))
	})
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "CRASH: "), "the decider died")
		for _, s := range services {
			traced(t, w, w.Serving(s) == "atlas" && w.Hosts["atlas"].Copies[s].Version == w.Latest(s) && !w.Hosts["heracles"].Copies[s].Running, s+" is served from home")
		}
		traced(t, w, !w.Moved() && !w.Marker && w.Promotions == w.Failbacks, "the target and the marker are the home's")
	}
	everyUndo(t, "the home back first", func(fail, undo int, done bool) *World {
		w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
		w.FailIn, w.CrashUndo, w.UndoDone = fail, undo, done
		w.Run(14, at(5, crash("atlas")))
		fails, undos := w.FailIn, w.CrashUndo
		w.FailIn, w.CrashUndo = 0, 0
		w.Run(90, at(15, restore("atlas")), at(20, restore("heracles")))
		w.FailIn, w.CrashUndo = fails, undos
		return w
	})
}

// The same for a failback: its undo starts the copies on the backup again, and a new failback then moves the group home.
func TestACrashInEveryUndoOfTheFailback(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "CRASH: "), "the decider died")
		atHomeWithEverything(t, w)
	}
	everyUndo(t, "failback", func(fail, undo int, done bool) *World {
		return failedBack(func(w *World) { w.FailIn, w.CrashUndo, w.UndoDone = fail, undo, done }, at(40, restore("heracles")))
	})
}

// Hermes stopped by a deploy in the middle of a step, and back at once: the plan goes on where it was, the marker is there whenever a copy runs,
// and no one is told of a failure.
func TestAStopAtEveryStepOfAPlan(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "STOP: "), "Hermes was stopped")
		traced(t, w, w.Promotions == 1 && w.Serving("gitea") == "heracles" && w.Marker && w.Moved() && w.Epoch == 2, "promoted once, with its marker")
		traced(t, w, !hasNote(w, "Heracles failover blocked"), "a stop is not a failure")
	}
	everyStep(t, "a stop in the promotion", func(k int) (*World, int) {
		w := promoted(func(w *World) { w.StopIn = k })
		return w, w.StopIn
	})
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "STOP: "), "Hermes was stopped")
		atHomeWithEverything(t, w)
		traced(t, w, !hasNote(w, "Failback to Atlas failed"), "a stop is not a failure")
	}
	everyStep(t, "a stop in the failback", func(k int) (*World, int) {
		w := failedBack(func(w *World) { w.StopIn = k })
		return w, w.StopIn
	})
}

// failedBack runs a promotion then a failback of group A (atlas back at 15, the owner allowing at once), with the injection set once promoted.
func failedBack(mod func(*World), events ...Event) *World {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	w.Run(14, at(5, crash("atlas"))) // promoted at 9
	if w.Promotions != 1 || w.Failbacks != 0 {
		panic("not promoted")
	}
	mod(w)
	w.Run(90, append(events, at(15, restore("atlas")))...)
	return w
}

func atHomeWithEverything(t *testing.T, w *World) {
	t.Helper()
	traced(t, w, w.Failbacks == 1 && w.Serving("gitea") == "atlas" && w.Serving("vaultwarden") == "atlas" && !w.Moved() && !w.Marker, "failed back")
	for _, s := range services {
		traced(t, w, w.Hosts["atlas"].Copies[s].Version == w.Latest(s), s+": the newest write is at home")
		traced(t, w, !w.Hosts["heracles"].Copies[s].Running, s+": the backup's copy is stopped")
	}
}

func TestAFailureAtEveryStepOfTheFailback(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "FAIL: "), "the failure happened")
		atHomeWithEverything(t, w)
	}
	everyStep(t, "a failure", func(k int) (*World, int) {
		w := failedBack(func(w *World) { w.FailIn = k })
		return w, w.FailIn
	})
}

func TestAFailureAtEveryStepOfTheHomesReceive(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "FAIL: "), "the failure happened")
		atHomeWithEverything(t, w)
	}
	everyStep(t, "a failure on the home", func(k int) (*World, int) {
		w := failedBack(func(w *World) { w.HomeFailIn = k })
		return w, w.HomeFailIn
	})
}

func TestACrashAtEveryStepOfTheFailback(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "CRASH: "), "the decider died")
		atHomeWithEverything(t, w)
	}
	everyStep(t, "a crash", func(k int) (*World, int) {
		w := failedBack(func(w *World) { w.CrashIn = k }, at(60, restore("heracles")))
		return w, w.CrashIn
	})
}

// A service that cannot start (its image is missing on the backup: 2026-10-22, kutt) costs only itself: the promotion is done and the group is
// promoted, the others serve, and the failure is retried every minute (docs/rollout/failover.md, "A degraded promotion").
func TestAServiceThatCannotStartCostsOnlyItself(t *testing.T) {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	w.BrokenStep = "vaultwarden"
	w.Run(30, at(5, crash("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Marker && w.Moved(), "promoted once, although a service did not start")
	traced(t, w, w.Serving("gitea") == "heracles", "the services before the broken one serve")
	traced(t, w, w.Serving("vaultwarden") == "", "the broken one does not")
	traced(t, w, hasLine(w, "degraded: not started: start docker/vaultwarden") && countLines(w, "repair: still not started") >= 10, "told, and retried every minute")
	traced(t, w, countLines(w, "FAIL: ") >= 2 && !hasLine(w, "promotion failed"), "not a failed promotion that is started again from the top")
}

func TestARepairedServiceStartsOnTheNextRetry(t *testing.T) {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	w.BrokenStep = "vaultwarden"
	w.Run(40, at(5, crash("atlas")), at(20, func(w *World) { w.BrokenStep = "" }))
	clean(t, w)
	traced(t, w, w.Serving("gitea") == "heracles" && w.Serving("vaultwarden") == "heracles", "started once it could")
	traced(t, w, hasLine(w, "repair: everything the promotion could not start is started"), "and the repair says so")
	traced(t, w, w.Promotions == 1, "without a second promotion")
	n := countLines(w, "repair: ")
	w.Run(60)
	traced(t, w, countLines(w, "repair: ") == n, "and nothing is retried after it")
}

func TestAFailbackFromADegradedPromotionGoesHomeWithEverything(t *testing.T) {
	w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	w.BrokenStep = "vaultwarden"
	w.Run(100, at(5, crash("atlas")), at(15, restore("atlas")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Failbacks == 1, "promoted degraded, and failed back once")
	atHomeWithEverything(t, w)
	traced(t, w, countLines(w, "repair: ") > 0 && !hasLine(w, "repair: everything"), "the broken service was never started on the backup")
	n := countLines(w, "repair: ")
	w.Run(130)
	traced(t, w, countLines(w, "repair: ") == n, "no repair is attempted once the group is home")
}

// The home answers again before the crashed decider is back: nothing goes on with the promotion by itself, since the home is not down any more. What
// it had begun is undone while no copy ran on the backup, and the home starts what its fence stopped meanwhile; from then on it is finished, and
// a failback is offered. Either way the group is served, by one host, and nothing is lost.
func TestTheHomeReturnsBeforeTheCrashedDecider(t *testing.T) {
	check = func(t *testing.T, w *World) {
		if w.c.TailnetClient && w.Promotions == 1 {
			// both hosts took writes while neither heard the other: the backup's go home, and what the home took meanwhile is kept aside
			traced(t, w, w.KeptAside["gitea"] > 0, "the home's own writes are kept")
		} else {
			clean(t, w)
		}
		traced(t, w, hasLine(w, "CRASH: "), "the decider died")
		for _, s := range services {
			traced(t, w, w.Serving(s) == "atlas", s+" is served from home")
			traced(t, w, w.Hosts["atlas"].Copies[s].Version == w.Latest(s), s+": the newest write is at home")
			traced(t, w, !w.Hosts["heracles"].Copies[s].Running, s+": no copy runs on the backup")
		}
		traced(t, w, !w.Moved() && !w.Marker, "the target and the marker are the home's")
		traced(t, w, w.Promotions == w.Failbacks, "a promotion that was finished was failed back")
	}
	for _, client := range []bool{false, true} {
		everyStep(t, fmt.Sprintf("a crash, client %v,", client), func(k int) (*World, int) {
			w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute); c.TailnetClient = client })
			w.CrashIn = k
			w.Run(14, at(5, crash("atlas")))
			left := w.CrashIn
			w.CrashIn = 0
			w.Run(60, at(15, restore("atlas")), at(20, restore("heracles")))
			return w, left
		})
	}
}

// The same when it is an undo that fails as the home comes back: it is tried again until the group is home.
func TestTheHomeReturnsWhileAFailedPromotionIsNotUndone(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "FAIL: "), "the failure happened")
		for _, s := range services {
			traced(t, w, w.Serving(s) == "atlas" && w.Hosts["atlas"].Copies[s].Version == w.Latest(s) && !w.Hosts["heracles"].Copies[s].Running, s+" is served from home")
		}
		traced(t, w, !w.Moved() && !w.Marker, "the target and the marker are the home's")
	}
	everyStep(t, "a failure", func(k int) (*World, int) {
		w := groupA(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
		w.FailIn, w.FailUndo = k, 3
		w.Run(10, at(5, crash("atlas")))
		left := w.FailIn
		w.FailIn = 0
		w.Run(90, at(10, restore("atlas")))
		return w, left
	})
}

// silentFailback runs a promotion and a failback of group A with an owner who never answers (promoted at 38, atlas back at 45, asked at 50, moved at
// 80), with the injection set once promoted. It returns the minutes no host served gitea from 81 on.
func silentFailback(t *testing.T, minutes int, mod func(*World), events ...Event) (*World, int) {
	t.Helper()
	w := groupA(nil)
	w.Run(44, at(5, crash("atlas")))
	if w.Promotions != 1 {
		t.Fatal("not promoted")
	}
	mod(w)
	down := 0
	events = append(events, at(45, restore("atlas")))
	for m := 45; m <= minutes; m++ {
		w.Run(m, events...)
		if m > 81 && w.Serving("gitea") == "" {
			down++
		}
	}
	return w, down
}

// Nobody answers at night: a failback that fails once, wherever it does, still ends with the group served, in minutes and without a new request.
func TestAFailedFailbackWithASilentOwnerIsServedAgainInMinutes(t *testing.T) {
	var down int
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "FAIL: "), "the failure happened")
		traced(t, w, down <= 5, fmt.Sprintf("nobody served it for %d minutes", down))
		traced(t, w, w.Serving("gitea") != "" && w.Serving("vaultwarden") != "", "served")
		if hasLine(w, "past the point of no return (1 in a row)") {
			atHomeWithEverything(t, w)
			traced(t, w, countLines(w, "ask failback") <= 7 && countLines(w, "notify: Moving Gitea back") == 1, "asked and announced once")
			traced(t, w, !hasNote(w, "Failback to Atlas failed"), "it is not said to be served from the backup")
		}
	}
	for _, undos := range []int{0, 1} {
		everyStep(t, fmt.Sprintf("a failure, %d of its undo,", undos), func(k int) (w *World, left int) {
			w, down = silentFailback(t, 130, func(w *World) { w.FailIn, w.FailUndo = k, undos })
			return w, w.FailIn
		})
	}
	everyStep(t, "a failure on the home", func(k int) (w *World, left int) {
		w, down = silentFailback(t, 130, func(w *World) { w.HomeFailIn = k })
		return w, w.HomeFailIn
	})
}

// Cloudflare's DNS stays away while the failback is past the point of no return: it is tried with a growing pause, told once an hour, and done as
// soon as it can be.
func TestAFailbackThatCannotBeFinishedIsTriedUntilItCan(t *testing.T) {
	cut := func(w *World) { w.DNSDown = true }
	w, _ := silentFailback(t, 200, func(*World) {}, at(80, cut), at(170, func(w *World) { w.DNSDown = false }))
	clean(t, w)
	atHomeWithEverything(t, w)
	n := 0
	for _, note := range w.Notes {
		if note == "Failback to Atlas is not finished" {
			n++
		}
	}
	traced(t, w, n == 2, fmt.Sprintf("told %d times in an hour and a half", n))
	traced(t, w, countLines(w, "notify: Moving Gitea back") == 1, "announced once")
}

// The home goes away again after it took the data: nothing is started over it, the owner is told that nothing serves, and the failback is finished
// when the home answers, with nobody asked again.
func TestTheHomeGoesAwayWithTheData(t *testing.T) {
	// step 5 is the check of the home's public address, the one after the receive
	w, _ := silentFailback(t, 200, func(w *World) { w.FailIn = 5 }, at(81, crash("atlas")), at(150, restore("atlas")))
	clean(t, w)
	traced(t, w, hasNote(w, "Gitea is down: Atlas went away with its data"), "told")
	traced(t, w, hasLine(w, "150 point the target home"), "finished as soon as the home answers")
	atHomeWithEverything(t, w)
}

// A failback cut short before the home was asked, and the home gone again: the backup's copies are started, not left stopped.
func TestTheHomeGoesAwayBeforeItHasTheData(t *testing.T) {
	check = func(t *testing.T, w *World) {
		clean(t, w)
		traced(t, w, hasLine(w, "CRASH: "), "the decider died")
		traced(t, w, w.Serving("gitea") == "heracles" && w.Serving("vaultwarden") == "heracles" && w.Marker, "the backup serves again")
	}
	for k := 1; k <= 3; k++ { // both stops and the lending window; from the request on, the home may have the data
		w, _ := silentFailback(t, 120, func(w *World) { w.CrashIn = k }, at(82, crash("atlas")), at(85, restore("heracles")))
		t.Run(fmt.Sprintf("before step %d", k), func(t *testing.T) { check(t, w) })
		w.Close()
	}
}
