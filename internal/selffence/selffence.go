// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package selffence is a home's guard against the split it cannot see (docs/rollout/failover.md, "Closing the split-tailnet gap"): a home cut off from the
// internet and from its decider looks down to the decider, which may promote the backup, while something that still reaches the home over the
// tailnet (its own CI runners on a cached DNS answer, a device using it as an exit node) keeps writing there. So a home that has seen neither the
// internet nor its decider for SelfFenceAfter, one minute before the earliest possible promotion, stops its own copies of the group. It starts
// them again only when it can tell that the group has not moved: from its decider (the home is still the owner, and has been since before the
// isolation began, and the decider's marker is not set), or, with the decider still out of reach, from Cloudflare (the home's pool is not
// pinned: pinning is a promotion's first step). When its decider says the group moved, it lets go: the fence keeps the copies stopped and the
// failback's receive starts them. It never starts anything it did not stop.
//
// Decide is the whole policy, a pure function, used by the daemon and by the simulator (internal/sim), so what the simulator proves is what runs.
package selffence

import (
	"fmt"
	"time"
)

// Modes of a group's self-fence (the manifest's failover_groups.<g>.self_fence).
const (
	ModeOff    = "off"
	ModeDryRun = "dry-run" // the default: it says what it would stop and start, and changes nothing
	ModeOn     = "on"
)

// Facts are what the home sees at one look.
type Facts struct {
	Now time.Time
	// Internet: one of several independent targets on the internet answered.
	Internet bool
	// Decider: the group's decider answered (over the tailnet, or at its public address).
	Decider bool
	// Placement is what the decider said about the group, when it answered with it (over the tailnet).
	Placement *Placement
	// PoolPinned is the home's Cloudflare pool as Cloudflare says it is now: true pinned (disabled), false not; nil when it could not be asked.
	PoolPinned *bool
	// Killed is the kill switch: nothing is stopped or started while it is set (the look still counts the isolation).
	Killed bool
}

// Placement is the decider's view of the group.
type Placement struct {
	Owner  string
	Since  time.Time // since when Owner has been the owner
	Marker bool      // the decider's promoted marker for the group is set
}

// State is what the self-fence keeps between looks (and across a restart of the daemon).
type State struct {
	// IsolatedSince is when the home last began to see neither the internet nor its decider (zero: it sees one of them).
	IsolatedSince time.Time `json:"isolated_since,omitzero"`
	// Fenced says the self-fence stopped the copies; From is when the isolation that made it stop began: a decider that has had the home as the
	// owner since before then says the group never moved.
	Fenced bool      `json:"fenced,omitempty"`
	From   time.Time `json:"from,omitzero"`
}

// Action is what one look does.
type Action string

const (
	None    Action = ""
	Stop    Action = "stop"    // stop the group's copies here
	Start   Action = "start"   // start again what the self-fence stopped
	Release Action = "release" // the group moved: forget the self-fence and start nothing (the fence and the failback have the copies)
)

// Decide is one look: the state after it, what to do, and why. after is SelfFenceAfter (failover.SelfFenceAfter of the group's policy).
func Decide(st State, f Facts, home string, after time.Duration) (State, Action, string) {
	if f.Internet || f.Decider {
		st.IsolatedSince = time.Time{}
		if !st.Fenced {
			return st, None, "the home sees the internet or its decider"
		}
		switch moved, known := unmoved(st, f, home); {
		case known && !moved:
			if f.Killed {
				return st, None, "the group has not moved, but the kill switch is set: the copies stay stopped"
			}
			st.Fenced, st.From = false, time.Time{}
			return st, Start, "the group has not moved"
		case known && moved:
			st.Fenced, st.From = false, time.Time{}
			return st, Release, "the group moved while the home was cut off: the fence and the failback have its copies"
		}
		return st, None, "cut off no longer, but it cannot yet tell whether the group moved (the decider is out of reach and Cloudflare could not be asked, or the pool is pinned)"
	}
	if st.IsolatedSince.IsZero() {
		st.IsolatedSince = f.Now
	}
	cut := f.Now.Sub(st.IsolatedSince)
	switch {
	case st.Fenced:
		return st, None, "still cut off: the copies stay stopped"
	case cut < after:
		return st, None, fmt.Sprintf("cut off from the internet and its decider for %s (it stops its copies at %s)", cut, after)
	case f.Killed:
		return st, None, fmt.Sprintf("cut off for %s, but the kill switch is set: nothing is stopped", cut)
	}
	st.Fenced, st.From = true, st.IsolatedSince
	return st, Stop, fmt.Sprintf("it has seen neither the internet nor its decider for %s", cut)
}

// unmoved says whether the group moved (moved), when it can be told (known): from the decider's placement when it answered with one, else from
// Cloudflare. A pinned pool says nothing for sure (a promotion pins first, but may not have gone on): it waits for the decider.
func unmoved(st State, f Facts, home string) (moved, known bool) {
	if f.Decider && f.Placement != nil {
		p := f.Placement
		return p.Owner != home || p.Marker || p.Since.After(st.From), true
	}
	if f.Internet && f.PoolPinned != nil && !*f.PoolPinned {
		return false, true
	}
	return false, false
}
