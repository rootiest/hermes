// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"os"
	"path/filepath"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Unsettled says what the group's last plan on this backup, a promotion or, of a group that is promoted, a failback, left that its decider's state does not know (failover.Obs.Left), and why when that
// is unclear: the plan's own record is the truth, not the state, which is saved only once a run has ended. promoted is what the state says.
func Unsettled(ctx context.Context, r *executor.Runner, b Backup, promoted bool) (failover.Left, string) {
	if promoted {
		return unsettledFailback(ctx, r, b)
	}
	p, err := PromotePlan(b)
	if err != nil {
		return failover.LeftNothing, "" // a promotion says so itself
	}
	left, rec, err := r.Left(ctx, p)
	found := failover.LeftNothing
	switch {
	case err != nil:
		return failover.LeftUnclear, err.Error()
	case left == executor.LeftShort:
		return failover.LeftShort, ""
	case left == executor.LeftBegun:
		found = failover.LeftBegun
	case rec != nil && rec.Status == state.PlanDone && b.marked():
		found = failover.LeftDone
	default:
		return failover.LeftNothing, ""
	}
	// a promotion of this host's that is over, because another host was given the group since, is not taken up again: its copy is the older one
	if at, away, err := b.targetAway(ctx); err != nil {
		return failover.LeftUnclear, "where the group's target points cannot be read: " + err.Error()
	} else if away {
		return failover.LeftUnclear, "plan " + rec.ID + " made this host serve the group, and its target points at " + at + " now, so another host was given the group since. Reconcile what only this host's copy has, stop it here and remove " + b.M.GroupMarker(b.Group)
	}
	return found, ""
}

func unsettledFailback(ctx context.Context, r *executor.Runner, b Backup) (failover.Left, string) {
	p, err := FailbackPlan(b)
	if err != nil {
		return failover.LeftNothing, "" // a failback says so itself
	}
	left, rec, err := r.Left(ctx, p)
	switch {
	case err != nil:
		return failover.LeftUnclear, err.Error()
	case left == executor.LeftShort:
		return failover.LeftShort, ""
	case left == executor.LeftBegun:
		return failover.LeftBegun, ""
	case rec != nil && rec.Status == state.PlanDone && !b.marked():
		return failover.LeftDone, ""
	}
	// moving the group home from here would put this host's copy over a newer one; a target that cannot be read stops nothing now
	if at, away, err := b.targetAway(ctx); err == nil && away {
		return failover.LeftUnclear, "its target points at " + at + ", not at " + b.Self + ": another host was given the group since. Reconcile what only this host's copy has, stop it here and remove " + b.M.GroupMarker(b.Group)
	}
	return failover.LeftNothing, ""
}

// targetAway says whether the group's DNS target points at another host than this one, and where. A group whose pool routes has a target that only
// follows: it says nothing.
func (b Backup) targetAway(ctx context.Context) (string, bool, error) {
	target := b.M.DNS.GroupTarget(b.Group)
	if target == "" || pool(b.M.FailoverGroups[b.Group]) != "" || b.Steps.DNS == nil {
		return "", false, nil
	}
	at, err := b.Steps.DNS.Address(ctx, target)
	if err != nil {
		return "", false, err
	}
	for h, host := range b.M.Hosts {
		if host.Public == at && at != "" {
			return h, h != b.Self, nil
		}
	}
	return at, true, nil
}

// marked says whether this backup's promoted marker for the group is set, and its own (not superseded).
func (b Backup) marked() bool {
	marker := b.M.GroupMarker(b.Group)
	if !filepath.IsAbs(marker) {
		marker = filepath.Join(b.HomeDir, marker)
	}
	c, err := os.ReadFile(marker)
	return err == nil && executor.MarkerSuperseded(c) == ""
}
