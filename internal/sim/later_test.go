// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package sim

// A group's second backup (docs/m4g.md), on group C's shape: home prometheus, backup heracles (which decides), atlas after it. Until the ordered
// deciders are built nothing promotes to atlas: these scenarios say what happens today, and the deciders' PR turns the ones that stay down around.

import (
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

// atlasUntouched checks that atlas's copy never ran and is the home's newest write when nothing has served since (the replica sends to it too).
func atlasUntouched(t *testing.T, w *World, current bool) {
	t.Helper()
	c := w.Hosts["atlas"].Copies["gitea"]
	traced(t, w, !c.Running && !hasLine(w, "on atlas"), "atlas's copy is never started")
	if current {
		traced(t, w, c.Version == w.Latest("gitea"), "atlas holds the newest write")
	}
}

// Scenario 8: a second backup present and idle changes nothing in the one-backup scenarios, to the line.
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
		"the decider lost first":   {180, []Event{at(5, crash("heracles")), at(10, crash("atlas"))}, nil},
		"both down, backup back":   {90, []Event{at(5, crash("atlas")), at(5, crash("heracles")), at(20, restore("heracles"))}, nil},
		"split tailnet":            {120, []Event{at(5, split)}, func(c *Config) { c.TailnetClient, c.Witnesses = true, []string{"hestia"}; allow(c) }},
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

// Scenario 1, today: the home and its first backup down at once. Atlas holds the newest copy and nothing promotes it: the group stays down.
func TestTodayTheHomeAndFirstBackupDownLeaveTheGroupDown(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Run(120, at(10, crash("prometheus")), at(10, crash("heracles")))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && w.Serving("gitea") == "", "nothing serves (M4g: atlas promotes, asked)")
	atlasUntouched(t, w, true)
}

// Scenario 2, today: the decider lost first, then the home. The same: nobody decides.
func TestTodayTheDeciderLostWithTheHomeLeavesTheGroupDown(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Run(120, at(5, crash("heracles")), at(10, crash("prometheus")))
	clean(t, w)
	traced(t, w, w.Promotions == 0 && w.Serving("gitea") == "" && w.Epoch == 1, "no decision (M4g: atlas decides once heracles cannot act)")
	atlasUntouched(t, w, true)
}

// Scenario 3, today: the first backup returns before the home and takes the group, as group A's backup does.
func TestTodayTheFirstBackupReturningBeforeTheHomeTakesTheGroup(t *testing.T) {
	w := groupC(nil)
	defer w.Close()
	w.Run(90, at(5, crash("prometheus")), at(5, crash("heracles")), at(20, restore("heracles")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && hasLine(w, "053 start gitea on the backup") && w.Serving("gitea") == "heracles", "heracles, back at 20, promotes at 53")
	atlasUntouched(t, w, false)
}

// Scenario 4, today: a partition between the two backups changes nothing: heracles decides alone, and promotes itself when the home is down.
func TestTodayAPartitionBetweenTheBackupsChangesNothing(t *testing.T) {
	w := groupC(func(c *Config) { c.Owner = Always(failover.Allow, time.Minute) })
	defer w.Close()
	w.Run(30, at(2, func(w *World) { w.Cut("heracles", "atlas") }), at(5, crash("prometheus")))
	clean(t, w)
	traced(t, w, w.Promotions == 1 && w.Serving("gitea") == "heracles", "heracles promotes")
	atlasUntouched(t, w, false)
}
