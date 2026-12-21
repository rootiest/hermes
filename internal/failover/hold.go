// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"sort"
	"time"
)

// A hold is a person in charge of a group (hermes failover hold), and so of every one of its deciders (docs/rollout/second-backup.md, "A hold on every decider"):
// the hold command tells each other decider at once, and each decider also takes the hold of any other it hears, so one that missed the command,
// or hears the decider it was written on for the last time, holds all the same. SyncHold is that second part, a pure function for the daemon and
// the simulator.

// HoldWord is a decider's hold of a group, as its hold file says and as it answers for it.
type HoldWord struct {
	Held bool      `json:"held"`
	Why  string    `json:"why,omitempty"`
	At   time.Time `json:"at,omitzero"`
	// By is the decider the hold was written on (the one a person ran hold on); a hold file that does not say is the host's own.
	By string `json:"by,omitempty"`
}

// SyncHold is what self's hold becomes from what it heard just now of the other deciders' (heard: only those that answered), and what changed ("":
// nothing). A hold self took from another decider is dropped once that decider answers that it holds nothing (a person released it there); self
// then takes any other's hold whose writer did not say so. A decider not heard changes nothing: its hold, as last heard, stands. Self's own hold
// is only ever removed by a person.
func SyncHold(self string, own HoldWord, heard map[string]HoldWord) (HoldWord, string) {
	if own.Held && own.By == "" {
		own.By = self
	}
	// released: a person released the hold on the decider it was written on (self's own, when self holds nothing)
	released := func(by string) bool {
		if by == self {
			return !own.Held || own.By != self
		}
		w, ok := heard[by]
		return ok && !w.Held
	}
	change := ""
	if own.Held && own.By != self && released(own.By) {
		own, change = HoldWord{}, "released on "+own.By
	}
	if own.Held {
		return own, change
	}
	hosts := make([]string, 0, len(heard))
	for h := range heard {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	for _, h := range hosts {
		w := heard[h]
		if w.By == "" {
			w.By = h
		}
		if w.Held && !released(w.By) {
			if change != "" {
				change += "; "
			}
			return w, change + "held on " + w.By + ", as " + h + " says: " + w.Why
		}
	}
	return own, change
}
