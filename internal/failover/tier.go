// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"fmt"
	"strings"
	"time"
)

// A group's deciders are in order (docs/rollout/second-backup.md): the decider, then the group's other backups. Each runs the same policy; Tier says when one must
// leave it held, as a hold file would. It is a pure function, used by the daemon and the simulator.

// DecidingFor is how old the last whole run of a group's live decider may be for its host to say that it decides the group: a run is due every
// LiveEvery. A decider that comes back after longer starts afresh (Resume).
const DecidingFor = 3 * LiveEvery

// SilentFor is how long the Hermes of a decider whose host answers must have been silent before the next one may ask.
const SilentFor = 10 * time.Minute

// Decides is what a decider's Hermes says of the group.
type Decides int

const (
	DecidesUnsaid Decides = iota // it does not say: a build from before the question, or it cannot tell
	DecidesYes                   // it has taken the group over and its decider runs
	DecidesNo                    // it has not, or its decider does not run
)

// Seen is what a decider finds this run of one before it.
type Seen struct {
	Answers bool // its Hermes answers this host
	Decides Decides
	Pings   bool          // this host reaches the machine with its own tailscale ping
	Reached bool          // a witness reaches it
	Silent  time.Duration // for how long its Hermes has answered none of this host's runs
	// Sign says that something else speaks for it being at work, or that this could not be ruled out: another host has heard its Hermes within
	// SilentFor or none could say, the group's public name does not point at the home, or cannot be read. Only read of a silent Hermes.
	Sign bool
}

// Ahead is a decider before this one in the group's order, as this one sees it now.
type Ahead struct {
	Host string
	// CanAct is any sign that it decides the group, or may be about to (Judge).
	CanAct bool
	// Silent, with CanAct false, is why a promotion here must be a person's: its machine answers and its Hermes does not, so nothing proves that it is not
	// running. "" when it is known not to decide.
	Silent string
}

// Judge says whether the decider host can act (D1). It cannot when its Hermes says that it does not decide the group, or when everything is silent: its
// Hermes, tailscale ping, and every witness. A machine that answers while its Hermes has been silent for SilentFor cannot either, as far as anyone can
// tell; that is no proof, so the next decider asks and never acts on silence. A Hermes that does not say what it decides is taken to decide.
func Judge(host string, s Seen) Ahead {
	switch {
	case s.Answers:
		return Ahead{Host: host, CanAct: s.Decides != DecidesNo}
	case !s.Pings && !s.Reached:
		return Ahead{Host: host}
	case s.Pings && !s.Sign && s.Silent >= SilentFor: // reached by a witness only: the path from here is what is cut
		return Ahead{Host: host, Silent: fmt.Sprintf("%s is up while its Hermes has not answered for %d min, so it may still be deciding", host, mins(s.Silent))}
	}
	return Ahead{Host: host, CanAct: true}
}

// Resume is a decider's state at its first run after a pause, saved being when the last run ended: it was not deciding (DecidingFor), and one of the
// group's other deciders may have asked, and acted, since. What it had counted and asked is dropped, so that it watches the outage from now on and never
// promotes at once on a request that ran out while it was away. It is for a group with several deciders; dropped is the request that no longer stands.
func Resume(s State, saved, now time.Time) (next State, dropped *Request) {
	if s.Promoted || now.Sub(saved) <= DecidingFor {
		return s, nil
	}
	dropped = s.Promote
	s.clearPromote()
	return s, dropped
}

// TierFacts are what one decider knows about the others, and about the group's placement.
type TierFacts struct {
	Self, Home string
	// Owner is the placement's owner of the group ("" when not known): the backup whose promoted marker is newest, else the home.
	Owner string
	// Promoted says this decider's own policy holds the group: it decides its own failback, whatever the deciders before it can do. So does one that
	// is the Owner without it: its promotion set the marker and did not end, and every other decider leaves the group to it.
	Promoted bool
	Ahead    []Ahead
	// Internet: this decider reaches the internet itself (it can read the group's DNS target); only read when Ahead is not empty.
	Internet bool
	// Drill: drill mode, whose checks are made up: the deciders before this one are taken as unable to act, the internet as there.
	Drill bool
	// Superseded names the backup whose newer promotion superseded this host's own (its marker says so, docs/rollout/second-backup.md D3): this host holds nothing,
	// whatever its state says, until a person reconciles its writes and removes the marker.
	Superseded string
}

// Tier says whether this decider's policy is held this run, and why. ahead says that it is only because a decider before it can act, no other backup
// holding the group: it decides nothing, and still settles what a promotion of its own left (Obs.Behind).
func Tier(f TierFacts) (held, ahead bool, why string) {
	switch {
	case f.Superseded != "":
		return true, false, fmt.Sprintf("this host's promotion was superseded by %s's: a person reconciles its writes and removes its marker", f.Superseded)
	case f.Promoted:
		return false, false, ""
	case f.Owner != "" && f.Owner != f.Home && f.Owner != f.Self:
		return true, false, f.Owner + " holds the group"
	case f.Drill, f.Owner != "" && f.Owner == f.Self:
		return false, false, ""
	}
	var can []string
	for _, a := range f.Ahead {
		if a.CanAct {
			can = append(can, a.Host)
		}
	}
	switch {
	case len(can) > 0:
		return true, true, fmt.Sprintf("%s can act: it decides", strings.Join(can, " and "))
	case len(f.Ahead) > 0 && !f.Internet:
		return true, false, "this host is cut off from the internet"
	}
	return false, false, ""
}
