// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"fmt"
	"strings"
)

// A group's deciders are in order (docs/rollout/second-backup.md): the decider, then the group's other backups. Each runs the same policy; Tier says when one must
// leave it held, as a hold file would. It is a pure function, used by the daemon and the simulator.

// Ahead is a decider before this one in the group's order, as this one sees it now.
type Ahead struct {
	Host string
	// CanAct is false only when everything says it cannot (D1): its Hermes API is silent over the tailnet, tailscale ping fails, and no witness
	// reaches it. Any sign of it is true.
	CanAct bool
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
