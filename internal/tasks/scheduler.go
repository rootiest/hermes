// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Timing of the scheduler.
const (
	StartDelay = time.Minute         // an overdue or never-run interval task first runs this long after start (not in the first seconds of a deploy)
	BusyRetry  = time.Minute         // a task that found the run lock taken tries again after this long
	Retention  = 90 * 24 * time.Hour // how long runs are kept
	housekeep  = 24 * time.Hour
)

// Scheduler runs a Runner's tasks when they are due, one at a time. A calendar slot (daily, weekly) missed while Hermes was down is skipped, not
// caught up; an "every" task counts from its last recorded run.
type Scheduler struct {
	R     *Runner
	After func(time.Duration) <-chan time.Time // time.After unless a test replaces it

	mu   sync.Mutex
	next map[string]time.Time
	cur  string           // the task running now
	due  map[string]Entry // the scheduled (not off) tasks
}

func (s *Scheduler) after(d time.Duration) <-chan time.Time {
	if s.After != nil {
		return s.After(d)
	}
	return time.After(d)
}

// due computes when a task is first due after (re)start.
func (s *Scheduler) initialDue(ctx context.Context, e Entry, now time.Time) time.Time {
	if every, ok := e.Cfg.Schedule.Every(); ok {
		due := now.Add(StartDelay)
		if last, err := s.R.State.Last(ctx, e.Task.Name()); err == nil && last != nil {
			if d := last.Finished.Add(every); d.After(due) {
				due = d
			}
		}
		return due
	}
	if c, ok := e.Task.(CatchUpper); ok {
		if last := c.LastDone(ctx); !last.IsZero() && e.Cfg.Schedule.Next(last).Before(now) {
			return now.Add(StartDelay) // a calendar slot missed while Hermes was down, that this task wants caught up
		}
	}
	return e.Cfg.Schedule.Next(now)
}

// nextDue is when a task is due again once a run has finished.
func nextDue(e Entry, finished time.Time) time.Time {
	return e.Cfg.Schedule.Next(finished)
}

// Prepare works out when each task is first due, so that Status has a next time from the moment it is called. Run calls it if the caller has not.
// Tasks that are off are not scheduled.
func (s *Scheduler) Prepare(ctx context.Context) {
	now := s.R.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next, s.due = map[string]time.Time{}, map[string]Entry{}
	for _, e := range s.R.Entries {
		if e.Cfg.Mode == manifest.ModeOff {
			continue
		}
		s.due[e.Task.Name()] = e
		s.next[e.Task.Name()] = s.initialDue(ctx, e, now)
	}
}

// Run schedules until ctx ends.
func (s *Scheduler) Run(ctx context.Context) {
	s.mu.Lock()
	prepared := s.due != nil
	s.mu.Unlock()
	if !prepared {
		s.Prepare(ctx)
	}
	nextHousekeep := s.R.now() // once at start, then daily

	for ctx.Err() == nil {
		name, at := s.earliest()
		hk := name == "" || nextHousekeep.Before(at)
		if hk {
			at = nextHousekeep
		}
		if d := at.Sub(s.R.now()); d > 0 {
			select {
			case <-ctx.Done():
				return
			case <-s.after(d):
			}
		}
		if hk {
			if n, err := s.R.State.Prune(ctx, s.R.now().Add(-Retention)); err != nil {
				s.R.logf("tasks: pruning old runs: %v", err)
			} else if n > 0 {
				s.R.logf("tasks: removed %d runs older than %d days from the state database", n, int(Retention.Hours()/24))
			}
			nextHousekeep = s.R.now().Add(housekeep)
			continue
		}
		s.setCur(name)
		run, err := s.R.Run(ctx, name, RunOptions{})
		s.setCur("")
		switch {
		case errors.Is(err, ErrBusy):
			s.R.logf("task %s: another run holds the lock; trying again in %v", name, BusyRetry)
			s.setNext(name, s.R.now().Add(BusyRetry))
		case err != nil && ctx.Err() == nil:
			s.R.logf("task %s: %v", name, err)
			s.setNext(name, nextDue(s.due[name], s.R.now()))
		default:
			fin := s.R.now()
			if run != nil {
				fin = run.Finished
			}
			s.setNext(name, nextDue(s.due[name], fin))
		}
	}
}

func (s *Scheduler) setNext(name string, t time.Time) {
	s.mu.Lock()
	s.next[name] = t
	s.mu.Unlock()
}

func (s *Scheduler) setCur(name string) {
	s.mu.Lock()
	s.cur = name
	s.mu.Unlock()
}

// earliest is the scheduled task that is due first ("" when none is scheduled); ties go to the name that sorts first.
func (s *Scheduler) earliest() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.next))
	for n := range s.next {
		names = append(names, n)
	}
	sort.Strings(names)
	var best string
	var at time.Time
	for _, n := range names {
		if best == "" || s.next[n].Before(at) {
			best, at = n, s.next[n]
		}
	}
	return best, at
}

// TaskStatus is one task as the API shows it.
type TaskStatus struct {
	Name      string     `json:"name"`
	Mode      string     `json:"mode"`      // as configured
	Effective string     `json:"effective"` // what it would run in now (the kill switch turns "on" into "dry-run")
	Schedule  string     `json:"schedule"`
	Next      *time.Time `json:"next,omitempty"`
	Running   bool       `json:"running,omitempty"`
	Last      *state.Run `json:"last,omitempty"`
}

// Overview is every task on this host.
type Overview struct {
	KillSwitch bool         `json:"kill_switch"`
	Tasks      []TaskStatus `json:"tasks"`
}

// Status describes every task: its settings, when it runs next and how its last run went. It is safe to call while the scheduler runs, and from a
// process that has no scheduler (then Next is empty).
func (r *Runner) Status(ctx context.Context, s *Scheduler) (Overview, error) {
	ov := Overview{KillSwitch: r.Killed(), Tasks: []TaskStatus{}}
	for _, e := range r.Entries {
		name := e.Task.Name()
		ts := TaskStatus{Name: name, Mode: e.Cfg.Mode, Effective: r.EffectiveMode(e.Cfg), Schedule: e.Cfg.Schedule.String()}
		if s != nil {
			s.mu.Lock()
			if t, ok := s.next[name]; ok {
				t := t.UTC()
				ts.Next = &t
			}
			ts.Running = s.cur == name
			s.mu.Unlock()
		}
		last, err := r.State.Last(ctx, name)
		if err != nil {
			return ov, err
		}
		ts.Last = last
		ov.Tasks = append(ov.Tasks, ts)
	}
	sort.Slice(ov.Tasks, func(i, j int) bool { return ov.Tasks[i].Name < ov.Tasks[j].Name })
	return ov, nil
}
