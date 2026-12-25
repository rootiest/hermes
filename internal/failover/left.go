// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"errors"
	"fmt"
	"time"
)

// Left is what a plan of the group left on this host that the policy's state does not say: Hermes died, or was stopped, before the plan or the
// run that began it ended. The policy settles it before it judges anything else.
type Left int

const (
	LeftNothing Left = iota
	// LeftShort: the plan stopped short of its point of no return and can be undone.
	LeftShort
	// LeftBegun: the plan only goes forward: it is past its point of no return, or what it began may hold data no other copy has.
	LeftBegun
	// LeftDone: the plan is done, and the state was not saved after it.
	LeftDone
	// LeftUnclear: what stands cannot be told, or is a person's to settle.
	LeftUnclear
)

// Retry is something that failed and is tried again after a backoff, and how the owner was told: once, again on a new error, or after an hour.
type Retry struct {
	Fails int       `json:",omitempty"` // in a row
	Next  time.Time `json:",omitzero"`  // not tried again before
	Told  time.Time `json:",omitzero"`
	Err   string    `json:",omitempty"`
}

// failed notes a failure at now; it returns how long until the next try, and whether the owner is told of this one.
func (r *Retry) failed(now time.Time, err string) (time.Duration, bool) {
	r.Fails++
	wait := promoteBackoff(r.Fails)
	r.Next = now.Add(wait)
	return wait, r.tell(now, err)
}

func (r *Retry) tell(now time.Time, err string) bool {
	if !r.Told.IsZero() && err == r.Err && now.Sub(r.Told) < BlockedEvery {
		return false
	}
	r.Told, r.Err = now, err
	return true
}

// seen says whether any check of the home finds it: there is no outage to promote for.
func (o Obs) seen() bool { return o.HTTP == Up || o.Tailscale == Up || o.Pool == PoolHealthy }

// settlePromotion deals with a promotion that this host's state does not know the end of, before the home is judged: one that is done makes the group
// promoted, one that only goes forward is finished, whatever the home does, and one short of that is undone once the home is seen again (while it is
// down, the policy's own decision carries it on). true: nothing else is judged this run.
func (m *machine) settlePromotion(o Obs) bool {
	switch o.Left {
	case LeftDone:
		m.tookOver(fmt.Sprintf("The promotion was done when Hermes restarted. %s runs on %s. You will be asked before it moves home.", m.c.What, m.c.Backup))
	case LeftBegun:
		if m.now.Before(m.s.PromoteRetry) {
			return true
		}
		m.logf("finishing the promotion that was cut short")
		err := m.fx.Promote()
		switch {
		case errors.Is(err, ErrStopped):
			m.logf("promotion: %v", err)
		case err != nil:
			m.blocked(err, "a promotion that was cut short could not be finished")
		default:
			m.tookOver(fmt.Sprintf("A promotion that was cut short is finished. %s now runs on %s. You will be asked before it moves home.", m.c.What, m.c.Backup))
		}
	case LeftShort:
		if !o.seen() {
			return false
		}
		if !m.now.Before(m.s.Undo.Next) {
			m.undoPromotion()
		}
	case LeftUnclear:
		if !o.seen() {
			return false // the policy's own promotion says what stands in its way
		}
		m.cancelPromote()
		if m.s.Undo.tell(m.now, o.LeftWhy) {
			m.logf("a promotion that was cut short cannot be settled: %s", o.LeftWhy)
			m.fx.Notify(Note{Title: m.c.Home + " answers, but " + m.c.What + " needs a look", Priority: "high", Tags: []string{"warning"},
				Body: fmt.Sprintf("%s answers, but a promotion on %s did not end and Hermes cannot settle it: %s. %s may not be reachable. "+
					"`hermes failover plans` on %s lists it. You are told again in an hour.", m.c.Home, m.c.Backup, o.LeftWhy, m.c.What, m.c.Backup)})
		}
	default:
		m.s.Undo = Retry{}
		return false
	}
	return true
}

// undoPromotion undoes a promotion that was cut short, the home being back.
func (m *machine) undoPromotion() {
	m.logf("%s answers again: undoing the promotion that was cut short", m.c.Home)
	err := m.fx.Abandon(KindPromote)
	if errors.Is(err, ErrStopped) {
		m.logf("undoing the promotion: %v", err)
		return
	}
	m.cancelPromote()
	if err != nil {
		wait, tell := m.s.Undo.failed(m.now, err.Error())
		m.logf("undoing the promotion failed (%d in a row): %v; trying again in %d min", m.s.Undo.Fails, err, mins(wait))
		if tell {
			m.fx.Notify(Note{Title: m.c.Home + " answers, but its failover is not undone", Priority: "high", Tags: []string{"warning"},
				Body: fmt.Sprintf("%s answers again. A promotion to %s was cut short and could not be undone: %v. %s may not be reachable. "+
					"Hermes tries again by itself (next in %d min; you are told again if the error changes, or in an hour).", m.c.Home, m.c.Backup, err, m.c.What, mins(wait))})
		}
		return
	}
	m.s.Undo = Retry{}
	m.fx.Notify(Note{Title: m.c.Home + " recovered", Priority: "default", Tags: []string{"white_check_mark"},
		Body: fmt.Sprintf("%s answers again. A promotion to %s was cut short and is undone: %s stays on %s.", m.c.Home, m.c.Backup, m.c.What, m.c.Home)})
}

// cancelPromote ends an open failover request, and the outage it was about.
func (m *machine) cancelPromote() {
	if r := m.s.Promote; r != nil {
		m.fx.Status(r.ID, StatusCancelled)
	}
	m.clearPromote()
}
