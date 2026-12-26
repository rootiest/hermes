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

// unclear notes a run that could not tell what a plan left, and says whether the owner is told: not of one look that failed (Docker or Cloudflare, just
// after a boot), and every hour.
func (m *machine) unclear(why string) bool {
	m.s.Undo.Fails++
	return m.s.Undo.Fails >= 3 && m.s.Undo.tell(m.now, why)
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
			// an outage: the policy's own promotion says what stands in its way, and is a person's to allow, since this host's copy may be an old one
			if m.askOnly == "" {
				m.askOnly = o.LeftWhy
			}
			return false
		}
		m.cancelPromote()
		if m.unclear(o.LeftWhy) {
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

// ErrHomeHasIt is a failback that failed after the home began to take the data: the copies here stay stopped, and it only goes forward.
var ErrHomeHasIt = errors.New("the home has the data, or may have it")

// ErrUndone is a failback that failed before that and was undone: the copies here serve again.
var ErrUndone = errors.New("it is undone")

// ErrNotUndone is a failback that failed before that and could not be undone: not every copy here may be started again.
var ErrNotUndone = errors.New("what it had stopped here is not all started again")

// settleFailback deals with a failback that did not end, before a new one is asked for: one that is done makes the group the home's, one that only
// goes forward is finished as soon as the home answers, with nobody asked again, and one short of that is undone unless the owner's decision to move
// home still stands and carries it on. true: nothing else is judged this run.
func (m *machine) settleFailback(o Obs, up bool) bool {
	switch o.Left {
	case LeftDone:
		m.wentHome("The failback was already done.")
	case LeftBegun:
		if !up {
			m.homeLeftWithData()
			return true
		}
		if m.s.UpSince.IsZero() {
			m.s.UpSince = m.now
		}
		if m.now.Before(m.s.Finish.Next) {
			return true
		}
		m.logf("finishing the failback")
		err := m.fx.Failback()
		switch {
		case errors.Is(err, ErrStopped):
			m.logf("failback: %v", err)
		case errors.Is(err, ErrUndone): // the home had not begun after all
			m.failbackFailed(err)
		case err != nil:
			m.unfinished(err)
		default:
			m.wentHome("The failback is finished.")
		}
	case LeftShort:
		if r := m.s.Failback; up && r != nil && !r.Rejected {
			return false
		}
		if !m.now.Before(m.s.Undo.Next) {
			m.undoFailback()
		}
	case LeftUnclear:
		if !up {
			return false
		}
		if m.unclear(o.LeftWhy) {
			m.logf("no failback is asked for: %s", o.LeftWhy)
			m.fx.Notify(Note{Title: m.c.What + " needs a look before it moves home", Priority: "high", Tags: []string{"warning"},
				Body: fmt.Sprintf("%s answers again, but Hermes does not move %s back to it: %s. %s may not be reachable. `hermes failover plans` on %s lists the plans. You are told again in an hour.",
					m.c.Home, m.c.What, o.LeftWhy, m.c.What, m.c.Backup)})
		}
	default:
		m.s.Undo, m.s.Finish = Retry{}, Retry{}
		return false
	}
	return true
}

// homeLeftWithData notes that the home went away after it began to take the data: the newest may be there, so nothing is started here on Hermes's own
// decision, and the owner is told that nothing serves.
func (m *machine) homeLeftWithData() {
	if !m.s.UpSince.IsZero() {
		m.s.UpSince = time.Time{} // one failed look is not said yet
		return
	}
	if m.s.Finish.tell(m.now, "the home is gone") {
		m.fx.Notify(Note{Title: m.c.What + " is down: " + m.c.Home + " went away with its data", Priority: "high", Tags: []string{"warning"},
			Body: fmt.Sprintf("%s stopped answering before the failback had ended, and holds the newest data of %s or may hold it. The copies on %s are stopped, as they were when the move began. "+
				"%s is NOT reachable. Hermes finishes the failback as soon as %s answers. You are told again in an hour.", m.c.Home, m.c.What, m.c.Backup, m.c.What, m.c.Home)})
	}
}

// undoFailback starts the copies here again after a failback that stopped them and will not go on.
func (m *machine) undoFailback() {
	m.logf("undoing the failback that was cut short")
	err := m.fx.Abandon(KindFailback)
	if errors.Is(err, ErrStopped) {
		m.logf("undoing the failback: %v", err)
		return
	}
	if err == nil {
		m.s.Undo = Retry{}
		m.fx.Notify(Note{Title: m.c.Backup + " serves " + m.c.What + " again", Priority: "default", Tags: []string{"white_check_mark"},
			Body: fmt.Sprintf("A failback to %s did not go on, and is undone.", m.c.Home)})
		return
	}
	wait, tell := m.s.Undo.failed(m.now, err.Error())
	m.logf("undoing the failback failed (%d in a row): %v; trying again in %d min", m.s.Undo.Fails, err, mins(wait))
	if tell {
		m.fx.Notify(Note{Title: "Failback to " + m.c.Home + " is not undone", Priority: "high", Tags: []string{"warning"},
			Body: fmt.Sprintf("A failback to %s did not go on, and what it stopped on %s could not all be started again: %v. %s may not be reachable. "+
				"Hermes tries again by itself (next in %d min; you are told again if the error changes, or in an hour).", m.c.Home, m.c.Backup, err, m.c.What, mins(wait))})
	}
}

// failbackFailed says what a failed failback left, and when it goes on: at once and by itself while nothing serves, else at the next reminder.
func (m *machine) failbackFailed(err error) {
	if errors.Is(err, ErrHomeHasIt) {
		m.unfinished(err)
		return
	}
	m.logf("failback failed: %v", err)
	body := fmt.Sprintf("%s is still serving %s (%v). It will try again after the next reminder interval.", m.c.Backup, m.c.What, err)
	if errors.Is(err, ErrNotUndone) {
		body = fmt.Sprintf("%s may not be reachable: %v. Hermes starts the copies on %s again by itself, and asks about the move after the next reminder interval.", m.c.What, err, m.c.Backup)
	}
	m.fx.Notify(Note{Title: "Failback to " + m.c.Home + " failed", Priority: "high", Tags: []string{"warning"}, Body: body})
	// keep serving; ask again later instead of retrying every run
	if r := m.s.Failback; r != nil {
		r.Rejected, r.Remind, r.Ignore = true, m.now, m.now
	}
}

// unfinished notes a try at a failback that only goes forward which did not end it: nothing serves, so it is tried again after a pause.
func (m *machine) unfinished(err error) {
	wait, tell := m.s.Finish.failed(m.now, err.Error())
	m.logf("failback failed past the point of no return (%d in a row): %v; trying again in %d min", m.s.Finish.Fails, err, mins(wait))
	if tell {
		m.fx.Notify(Note{Title: "Failback to " + m.c.Home + " is not finished", Priority: "high", Tags: []string{"warning"},
			Body: fmt.Sprintf("%s has %s's data, or may have it, and the move is not finished: %v. The copies on %s are stopped, so %s may NOT be reachable. "+
				"Hermes tries again by itself (next in %d min; you are told again if the error changes, or in an hour).", m.c.Home, m.c.What, err, m.c.Backup, m.c.What, mins(wait))})
	}
}

// wentHome makes the group the home's again, and says so.
func (m *machine) wentHome(body string) {
	if r := m.s.Failback; r != nil {
		m.fx.Status(r.ID, StatusFailbackDone)
	}
	m.clearFailback()
	m.s.Promoted, m.s.Undo, m.s.Finish = false, Retry{}, Retry{}
	m.fx.Notify(Note{Title: m.c.What + " is back on " + m.c.Home, Priority: "default", Tags: []string{"white_check_mark"}, Body: body})
}
