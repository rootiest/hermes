// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package selffence is a home's guard against the split it cannot see (docs/rollout/failover.md, "Closing the split-tailnet gap"): a home cut off from the
// internet and from its decider looks down to the decider, which may promote the backup, while something that still reaches the home over the
// tailnet (its own CI runners on a cached DNS answer, a device using it as an exit node) keeps writing there. So a home that has seen neither the
// internet nor its decider for SelfFenceAfter, one minute before the earliest possible promotion, stops its own copies of the group. It starts
// them again only when it can tell that the group has not moved: from its decider (the home is still the owner, with no change of owner since before
// the isolation began, and the decider's marker is not set), or, with the decider still out of reach, from Cloudflare (the home's pool is not
// pinned: pinning is a promotion's first step). When its decider says the group moved, it lets go: the fence keeps the copies stopped and the
// failback's receive starts them. It never starts anything it did not stop.
//
// A group with a second backup has deciders after the first (docs/rollout/second-backup.md), which may act once the ones before them cannot. So a decider
// the home sees keeps it running only while no later one could act without the home knowing: that decider decides the group and sees the internet
// itself (the later ones then see it, and leave the group to it), or every later one answers the home too (and so sees it up). A home and a first backup cut off together, still
// seeing each other, are cut off (Facts.cutOff), and what that backup says of the group is not enough to start again (unmoved).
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
	// DeciderOnline is whether the decider says it sees the internet itself; nil when it did not say (it is not asked in a group with one backup, and a
	// build from before the question does not answer it), which counts as no.
	DeciderOnline *bool
	// DeciderAbstains: the decider says that it does not decide the group (failover.DecidesNo). The next one then decides, whatever this one sees.
	DeciderAbstains bool
	// Later are the group's deciders after the first, in order, as the home sees them now; empty for a group with one backup.
	Later []Later
	// PoolPinned is the home's Cloudflare pool as Cloudflare says it is now: true pinned (disabled), false not; nil when it could not be asked.
	PoolPinned *bool
	// Received says the home has the data back from the group's promotion (its receive is done) while the failback has not ended: its copies are the
	// newest, and no backup starts its own again.
	Received bool
	// Killed is the kill switch: nothing is stopped or started while it is set (the look still counts the isolation).
	Killed bool
}

// Placement is the decider's view of the group.
type Placement struct {
	Host   string // the decider that says it: each host counts epochs of its own
	Owner  string
	Epoch  int64         // one more at every change of owner that host recorded
	Since  time.Time     // since when Owner has been the owner, by the decider's clock: shown, never compared with a time of this host's
	Age    time.Duration // how long Owner has been the owner, both ends by the decider's clock
	Marker bool          // the decider's promoted marker for the group is set
}

// Word is who the decider said the group's owner was, and in which epoch.
type Word struct {
	Host  string `json:"host"`
	Owner string `json:"owner"`
	Epoch int64  `json:"epoch"`
}

// ageMargin is how much longer than the cut an owner must have been the owner to count as the one from before it, when only ages can be compared:
// the answer's way here, whole seconds, and the looks' pause.
const ageMargin = time.Minute

// Later is one of the group's deciders after the first.
type Later struct {
	Host    string
	Answers bool  // its Hermes answers the home over the tailnet: it sees the home, and does not promote
	Online  *bool // whether it says it sees the internet itself; nil when it did not say
	Holds   *bool // whether it says it has the group's promoted marker; nil when it did not say
	// Abstains: it says that it does not decide the group (Facts.DeciderAbstains).
	Abstains bool
}

// cutOff says whether the group may be promoted without the home knowing, and why. The deciders act in order, each only while every one before it cannot
// (failover.Tier): one that answers the home does not act itself, and with the internet it is seen by the ones after it, so none of them does. One that
// says it does not decide the group holds none of them back: only the ones after it count.
func (f Facts) cutOff() (cut bool, why string) {
	switch {
	case f.Internet:
		return false, ""
	case !f.Decider:
		return true, "it has seen neither the internet nor its decider"
	case yes(f.DeciderOnline) && !f.DeciderAbstains:
		return false, ""
	}
	before := "its decider does not see it either"
	if f.DeciderAbstains {
		before = "its decider does not decide the group"
	}
	for _, l := range f.Later {
		if !l.Answers {
			return true, fmt.Sprintf("it has not seen the internet, %s, and %s, which may then decide, does not answer", before, l.Host)
		}
		if yes(l.Online) && !l.Abstains {
			return false, ""
		}
	}
	return false, ""
}

func yes(b *bool) bool { return b != nil && *b }

// State is what the self-fence keeps between looks (and across a restart of the daemon).
type State struct {
	// IsolatedSince is when the home last began to see neither the internet nor its decider (zero: it sees one of them).
	IsolatedSince time.Time `json:"isolated_since,omitzero"`
	// Fenced says the self-fence stopped the copies; From is when the isolation that made it stop began.
	Fenced bool      `json:"fenced,omitempty"`
	From   time.Time `json:"from,omitzero"`
	// Received is Facts.Received as it was when the copies were stopped.
	Received bool `json:"received,omitempty"`
	// Known is what the decider last said while the home was not cut off (nil: nothing yet): whether the group moved is told by a change of it.
	Known *Word `json:"known,omitempty"`
	// Seen is when the home last saw the internet or its decider.
	Seen time.Time `json:"seen,omitzero"`
}

// maxGap is how long after the last look that saw something a cut off home counts from its own first look. After a longer pause (the host was down, the
// daemon did not run) nobody knows when the cut began, and the group may have been promoted meanwhile: it counts from that last look.
const maxGap = time.Minute

// Action is what one look does.
type Action string

const (
	None    Action = ""
	Stop    Action = "stop"    // stop the group's copies here
	Keep    Action = "keep"    // still cut off: stop any copy that runs again (an update that ended, a reboot), and remember it with the others
	Start   Action = "start"   // start again what the self-fence stopped
	Release Action = "release" // the group moved: forget the self-fence and start nothing (the fence and the failback have the copies)
)

// Decide is one look: the state after it, what to do, and why. after is SelfFenceAfter (failover.SelfFenceAfter of the group's policy).
func Decide(st State, f Facts, home string, after time.Duration) (State, Action, string) {
	isolated, alone := f.cutOff()
	if !isolated {
		st.IsolatedSince, st.Seen = time.Time{}, f.Now
		if !st.Fenced {
			st.learn(f.Placement)
			return st, None, "the home sees the internet or its decider"
		}
		switch moved, known := unmoved(st, f, home); {
		case known && !moved:
			if f.Killed {
				return st, None, "the group has not moved, but the kill switch is set: the copies stay stopped"
			}
			st.Fenced, st.From, st.Received = false, time.Time{}, false
			st.learn(f.Placement)
			return st, Start, "the group has not moved"
		case known && moved:
			st.Fenced, st.From, st.Received = false, time.Time{}, false
			st.learn(f.Placement)
			return st, Release, "the group moved while the home was cut off, or may have: the fence and the failback have its copies"
		}
		return st, None, "cut off no longer, but it cannot yet tell whether the group moved (a decider is out of reach and Cloudflare could not be asked, or the pool is pinned)"
	}
	if st.IsolatedSince.IsZero() {
		st.IsolatedSince = f.Now
		if !st.Seen.IsZero() && f.Now.Sub(st.Seen) > maxGap {
			st.IsolatedSince = st.Seen
		}
	}
	cut := f.Now.Sub(st.IsolatedSince)
	switch {
	case st.Fenced && f.Killed:
		return st, None, "still cut off, but the kill switch is set: nothing more is stopped"
	case st.Fenced:
		return st, Keep, "still cut off: the copies stay stopped"
	case cut < after:
		return st, None, fmt.Sprintf("cut off for %s (it stops its copies at %s): %s", cut, after, alone)
	case f.Killed:
		return st, None, fmt.Sprintf("cut off for %s, but the kill switch is set: nothing is stopped", cut)
	}
	st.Fenced, st.From, st.Received = true, st.IsolatedSince, f.Received
	return st, Stop, fmt.Sprintf("cut off for %s: %s", cut, alone)
}

func (st *State) learn(p *Placement) {
	if p != nil && p.Epoch > 0 {
		st.Known = &Word{Host: p.Host, Owner: p.Owner, Epoch: p.Epoch}
	}
}

// changed says whether the owner p names came with a change since before the cut, or may have. The clocks of two hosts are never compared: the word from
// before the cut is, by the epochs of the host that said it; without one, how long the owner has been it, by the decider's clock, with how long ago the
// cut began, by the home's. One change that brought the group home is a failback that ended as the home was cut off.
func (st State) changed(p *Placement, home string, now time.Time) bool {
	if k := st.Known; k != nil && k.Host == p.Host && p.Epoch > 0 {
		same := p.Epoch == k.Epoch && p.Owner == k.Owner
		wentHome := p.Epoch == k.Epoch+1 && p.Owner == home && k.Owner != home
		return !same && !wentHome
	}
	return p.Age < now.Sub(st.From)+ageMargin
}

// unmoved says whether the group moved (moved), when it can be told (known): from the decider's placement when it answered with one, else from
// Cloudflare. A pinned pool says nothing for sure (a promotion pins first, but may not have gone on): it waits for the decider. The decider may not have
// heard yet of a later one's promotion, so its word that the group is at home counts only with each later one's own, or Cloudflare's for one that is silent.
// A home that had the data back when it was cut off (st.Received) is not kept stopped by the promotion it came back from, only by a newer one.
func unmoved(st State, f Facts, home string) (moved, known bool) {
	p := f.Placement
	back := st.Received && p != nil && p.Owner != home && !st.changed(p, home, f.Now)
	silent := false
	for _, l := range f.Later {
		if yes(l.Holds) && !(back && l.Host == p.Owner) {
			return true, true
		}
		silent = silent || l.Holds == nil
	}
	pinned := f.PoolPinned != nil && *f.PoolPinned
	notPinned := f.Internet && f.PoolPinned != nil && !pinned
	switch {
	case !f.Decider || p == nil:
		return false, notPinned
	case back:
		return false, true
	case p.Owner != home || p.Marker || (!st.Received && st.changed(p, home, f.Now)):
		return true, true
	case pinned: // a promotion points the target before it sets its marker: this one may be on its way
		return false, false
	}
	return false, !silent || notPinned
}
