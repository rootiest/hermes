// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package jobs

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Job states the status page and the API use.
const (
	StateOK      = "ok"
	StateFailed  = "failed"  // its last run exited non-zero
	StateStale   = "stale"   // no success within max_age
	StateWaiting = "waiting" // not seen to run yet, but not for long enough to say so
	StatePending = "pending" // a scheduled job that is due, within its grace: a /notices line, not a problem
)

// Watch is one job the manifest asks Hermes to watch.
type Watch struct {
	Name   string
	MaxAge time.Duration // 0 for a scheduled job
	// Schedule and Grace, for a job that does not run at a fixed time: due at the first scheduled time after its last success, pending for Grace,
	// then stale (manifest.Job.Schedule). Schedule is nil for a job judged by MaxAge.
	Schedule *schedule.Schedule
	Grace    time.Duration
	Artifact string // an absolute path, or "" for a job seen through the wrapper
	Quiet    bool   // the job pushes its own failures: a failed run is not a problem until it has gone MaxAge without succeeding
}

// WatchesFor reads a host's jobs from the manifest, resolving artifact paths against the home directory.
func WatchesFor(h manifest.Host, home string) ([]Watch, error) {
	names := make([]string, 0, len(h.Jobs))
	for n := range h.Jobs {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []Watch
	for _, n := range names {
		j := h.Jobs[n]
		w := Watch{Name: n, Artifact: j.Artifact, Quiet: !j.Alerts()}
		if j.Schedule != "" {
			sc, err := schedule.Parse(j.Schedule)
			if err != nil {
				return nil, fmt.Errorf("job %s: %w", n, err)
			}
			if w.Grace, err = time.ParseDuration(j.Grace); err != nil {
				return nil, fmt.Errorf("job %s: grace: %w", n, err)
			}
			w.Schedule = &sc
		} else {
			age, err := time.ParseDuration(j.MaxAge)
			if err != nil {
				return nil, fmt.Errorf("job %s: max_age: %w", n, err)
			}
			w.MaxAge = age
		}
		if w.Artifact != "" && !strings.HasPrefix(w.Artifact, "/") {
			w.Artifact = home + "/" + w.Artifact
		}
		out = append(out, w)
	}
	return out, nil
}

// Status is one watched job as the API shows it.
type Status struct {
	Name     string    `json:"name"`
	State    string    `json:"state"`
	MaxAge   string    `json:"max_age,omitempty"`
	Schedule string    `json:"schedule,omitempty"`
	Grace    string    `json:"grace,omitempty"`
	Due      time.Time `json:"due,omitempty"` // a scheduled job: when it is (or was) next due
	Artifact string    `json:"artifact,omitempty"`
	LastRun  time.Time `json:"last_run,omitempty"`
	LastExit *int      `json:"last_exit,omitempty"`
	LastOK   time.Time `json:"last_ok,omitempty"`
	Line     string    `json:"problem,omitempty"` // the /problems line, when there is one
	Notice   string    `json:"notice,omitempty"`  // the /notices line of a pending job
}

// Describe says how the job is judged, for logs: "within 7h", or "on sun 03:00 with 48h grace".
func (w Watch) Describe() string {
	if w.Schedule != nil {
		return fmt.Sprintf("on %s with %s grace", w.Schedule, within(w.Grace))
	}
	return "within " + within(w.MaxAge)
}

// judge judges a job by its last success (or, never having succeeded, the time it was first seen): late says whether it has gone too long, and
// for a scheduled job pending whether it is due but within its grace. why ends the stale line: "expected within 15m", or for a scheduled job when it
// was due. due is a scheduled job's due time.
func (w Watch) judge(anchor, now time.Time) (late, pending bool, due time.Time, why string) {
	if w.Schedule == nil {
		return now.Sub(anchor) > w.MaxAge, false, time.Time{}, "expected within " + within(w.MaxAge)
	}
	due = w.Schedule.Next(anchor)
	why = fmt.Sprintf("due %s UTC, not done within its %s grace", due.Format("2006-01-02 15:04"), within(w.Grace))
	switch {
	case now.Before(due):
		return false, false, due, why
	case now.Before(due.Add(w.Grace)):
		return false, true, due, why
	}
	return true, false, due, why
}

// pendingLine is the /notices line of a scheduled job that is due.
func (w Watch) pendingLine(due time.Time) string {
	return fmt.Sprintf("task %s pending: due %s UTC, stale after %s UTC", w.Name, due.Format("2006-01-02 15:04"), due.Add(w.Grace).Format("2006-01-02 15:04"))
}

// Observer turns what is recorded about the watched jobs into /problems lines.
type Observer struct {
	State   *state.DB
	Watches []Watch
	Now     func() time.Time
	// Stat gives the modification time of an artifact file; os.Stat unless a test replaces it.
	Stat func(path string) (time.Time, error)
}

func (o *Observer) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o *Observer) stat(path string) (time.Time, error) {
	if o.Stat != nil {
		return o.Stat(path)
	}
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}, err
	}
	return st.ModTime(), nil
}

// Start notes every wrapped job as seen (so "has not run for max_age" is counted from now, not from the beginning of time).
func (o *Observer) Start(ctx context.Context) error {
	for _, w := range o.Watches {
		if w.Artifact != "" {
			continue
		}
		if err := o.State.SeenJob(ctx, w.Name, o.now()); err != nil {
			return err
		}
	}
	return nil
}

// ago says how long ago in a few words: "5 min", "3 h", "2 d".
func ago(d time.Duration) string {
	switch {
	case d < 0:
		return "0 min"
	case d < 90*time.Minute:
		return fmt.Sprintf("%d min", int(d.Round(time.Minute).Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Round(time.Hour).Hours()))
	}
	return fmt.Sprintf("%d d", int((d+12*time.Hour).Hours()/24))
}

// within says how long a max_age is, without the zeros of Duration.String: "15m", "7h", "30h".
func within(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return d.String()
}

// Statuses judges every watched job now.
func (o *Observer) Statuses(ctx context.Context) ([]Status, error) {
	now := o.now()
	out := make([]Status, 0, len(o.Watches))
	for _, w := range o.Watches {
		st := Status{Name: w.Name, Artifact: w.Artifact, State: StateOK}
		if w.Schedule != nil {
			st.Schedule, st.Grace = w.Schedule.String(), within(w.Grace)
		} else {
			st.MaxAge = within(w.MaxAge)
		}
		if w.Artifact != "" {
			mt, err := o.stat(w.Artifact)
			switch {
			case err != nil:
				what := "expected written within " + within(w.MaxAge)
				if w.Schedule != nil {
					what = "expected written " + w.Describe()
				}
				st.State, st.Line = StateStale, fmt.Sprintf("task %s stale: %s is not there (%s)", w.Name, w.Artifact, what)
			default:
				st.LastOK = mt.UTC()
				late, pending, due, why := w.judge(mt, now)
				st.Due = due
				switch {
				case late:
					st.State, st.Line = StateStale, fmt.Sprintf("task %s stale: %s last written %s ago, %s", w.Name, w.Artifact, ago(now.Sub(mt)), why)
				case pending:
					st.State, st.Notice = StatePending, w.pendingLine(due)
				}
			}
			out = append(out, st)
			continue
		}
		j, err := o.State.Job(ctx, w.Name)
		if err != nil {
			return nil, err
		}
		switch {
		case j == nil || j.LastFinished.IsZero():
			since := now
			if j != nil {
				since = j.FirstSeen
			}
			st.State = StateWaiting
			late, pending, due, why := w.judge(since, now)
			st.Due = due
			switch {
			case late:
				st.State, st.Line = StateStale, fmt.Sprintf("task %s stale: not seen to run since Hermes began watching it %s ago (%s)", w.Name, ago(now.Sub(since)), why)
			case pending:
				st.State, st.Notice = StatePending, w.pendingLine(due)
			}
		default:
			exit := j.LastExit
			st.LastRun, st.LastExit, st.LastOK = j.LastFinished, &exit, j.LastOK
			anchor := j.LastOK
			if anchor.IsZero() {
				anchor = j.FirstSeen
			}
			late, pending, due, why := w.judge(anchor, now)
			st.Due = due
			switch {
			case j.LastExit != 0 && w.Quiet && !j.LastOK.IsZero() && !late:
				st.State = StateFailed // shown, not reported: the script says so itself, and the job has succeeded within max_age
			case j.LastExit != 0:
				last := "it has not succeeded since Hermes began watching it"
				if !j.LastOK.IsZero() {
					last = "last ok " + ago(now.Sub(j.LastOK)) + " ago"
				}
				st.State, st.Line = StateFailed, fmt.Sprintf("task %s failed (exit %d, %s UTC): %s", w.Name, j.LastExit, j.LastFinished.Format("2006-01-02 15:04"), last)
			case (j.LastOK.IsZero() && w.Schedule == nil) || late:
				st.State, st.Line = StateStale, fmt.Sprintf("task %s stale: last ok %s ago, %s", w.Name, ago(now.Sub(j.LastOK)), why)
			case pending:
				st.State, st.Notice = StatePending, w.pendingLine(due)
			}
		}
		out = append(out, st)
	}
	return out, nil
}

// Problems is the /problems lines for the watched jobs that are failed or stale. A database that cannot be read says so rather than saying nothing.
func (o *Observer) Problems(ctx context.Context) []string {
	sts, err := o.Statuses(ctx)
	if err != nil {
		return []string{fmt.Sprintf("task jobs cannot read the state database: %v", err)}
	}
	var out []string
	for _, s := range sts {
		if s.Line != "" {
			out = append(out, s.Line)
		}
	}
	sort.Strings(out)
	return out
}

// Notices is the /notices lines for the scheduled jobs that are due but within their grace: shown on the status page, never alerted. A database that
// cannot be read gives none (Problems says so).
func (o *Observer) Notices(ctx context.Context) []string {
	sts, err := o.Statuses(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range sts {
		if s.Notice != "" {
			out = append(out, s.Notice)
		}
	}
	sort.Strings(out)
	return out
}
