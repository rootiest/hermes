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
		traced(t, w, w.Promotions == 1 && w.Serving("gitea") == "heracles" && w.Serving("vaultwarden") == "heracles" && w.Pinned && w.Marker,
			"tried again a minute later, and promoted")
	}
	everyStep(t, "a failure", func(k int) (*World, int) {
		w := promoted(func(w *World) { w.FailIn = k })
		return w, w.FailIn
	})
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
	traced(t, w, w.Failbacks == 1 && w.Serving("gitea") == "atlas" && w.Serving("vaultwarden") == "atlas" && !w.Pinned && !w.Marker, "failed back")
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
