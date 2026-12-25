// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Codes of the drift findings the shadow raises (stable, safe to match on).
const (
	DriftMismatch = "replica-mismatch" // the copy has not matched the old pull's for a while
	DriftGap      = "replica-gap"      // the comparison could not be made for a while
	DriftStale    = "replica-stale"    // no comparison at all for a while: the shadow has stopped
	// DriftStandby is the finding of a service Hermes installs (the cutover, docs/rollout/replication.md): its standby copy has not been refreshed for a while. Unlike the others
	// it is not evidence but a standby going out of date, which the old pulls' alerts said; it is also a /problems line.
	DriftStandby = "replica-standby-stale"
)

// ShadowSubject is one thing the fallback compares: a database file, or a tree (its name ends in "/", as in replica_runs).
type ShadowSubject struct {
	Service string
	Subject string
	Every   time.Duration // how often it is compared (0: not known)
	// Install says Hermes installs this subject into the standby path (replica.install): it is judged by its standby copy being refreshed, not by a comparison.
	Install bool
	// Host names this host in messages (its nickname).
	Host string
	// Quiet says the standby is deliberately not refreshed now (this host is promoted, or the kill switch is set): no finding.
	Quiet func() bool
}

// Finding is a drift finding of the shadow, in the terms the catalog uses.
type Finding struct {
	Severity string // "warn": the old pull still serves the fallback, so this is evidence, not an outage
	Code     string
	Service  string
	Message  string
	// Subject and Reason are set on a DriftStandby finding: the /problems line is "standby <service>/<subject> <reason>", the status page's key for one standby copy,
	// so each alerts once when it goes out of date and once when it is current again.
	Subject, Reason string
}

// Shadow judges the recorded comparisons: it writes a line to the log when a subject's state changes and once for every day it stays clean, and it keeps the
// findings for a mismatch, a gap or a silence that lasts. It reads the runs in state.db, and deletes the old ones.
type Shadow struct {
	State    *state.DB
	Subjects []ShadowSubject
	Window   time.Duration // the clean stretch that counts (default DefaultWindow)
	Poll     time.Duration // how often it looks (default 10 minutes)
	Started  time.Time     // when this process started: a subject with no comparison yet is not "stale" before a few intervals have passed
	Logf     func(format string, args ...any)
	Now      func() time.Time

	mu       sync.Mutex
	findings []Finding
	last     map[string]string // service/subject -> the last thing logged about it
	pruned   time.Time         // when old runs were last deleted; only Check uses it
}

// RunRetention is how long the runs are kept, and pruneEvery how often older ones are deleted. The judgements look back over the window and a day.
const (
	RunRetention = 14 * 24 * time.Hour
	pruneEvery   = 24 * time.Hour
)

// prune deletes the runs past their retention, once a day, and gives their space back.
func (s *Shadow) prune(ctx context.Context, now time.Time) error {
	if !s.pruned.IsZero() && now.Sub(s.pruned) < pruneEvery {
		return nil
	}
	n, err := s.State.PruneReplicaRuns(ctx, now.Add(-max(RunRetention, s.window()+48*time.Hour)))
	if err != nil {
		return fmt.Errorf("deleting old replica runs: %w", err)
	}
	s.pruned = now
	compacted, err := s.State.Compact(ctx)
	if err != nil {
		return fmt.Errorf("compacting the state database: %w", err)
	}
	if s.Logf != nil && (n > 0 || compacted) {
		s.Logf("hermes: shadow: deleted %d replica run(s) older than %s%s", n, ago(RunRetention), map[bool]string{true: ", and compacted the state database"}[compacted])
	}
	return nil
}

func (s *Shadow) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Shadow) window() time.Duration {
	if s.Window > 0 {
		return s.Window
	}
	return DefaultWindow
}

// Findings returns the findings of the latest check.
func (s *Shadow) Findings() []Finding {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Finding(nil), s.findings...)
}

// Run checks until ctx ends.
func (s *Shadow) Run(ctx context.Context) {
	poll := s.Poll
	if poll <= 0 {
		poll = 10 * time.Minute
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		if err := s.Check(ctx); err != nil && s.Logf != nil && ctx.Err() == nil {
			s.Logf("hermes: shadow: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// persistFor is how long a mismatch or a gap must have lasted before it is a finding: a single odd comparison is not, and at a slow schedule two are not
// enough either.
func persistFor(every time.Duration) time.Duration {
	return max(time.Hour, 2*every)
}

// silentFor is how long without any comparison (even a failed one) says that the shadow has stopped.
func silentFor(every time.Duration) time.Duration {
	return max(30*time.Minute, 3*every+10*time.Minute)
}

// Check looks at the comparisons recorded so far: it logs what changed and replaces the findings.
func (s *Shadow) Check(ctx context.Context) error {
	now := s.now()
	if err := s.prune(ctx, now); err != nil && s.Logf != nil && ctx.Err() == nil {
		s.Logf("hermes: shadow: %v", err) // tried again later: the judgement does not depend on it
	}
	window := s.window()
	every := map[string]time.Duration{}
	for _, sub := range s.Subjects {
		every[sub.Service+"/"+sub.Subject] = sub.Every
	}
	stats, err := s.State.ReplicaStats(ctx, now.Add(-window-24*time.Hour), now.Add(-FlapLookback))
	if err != nil {
		return err
	}
	ev := Assess(stats, now, window, func(service, subject string) time.Duration { return every[service+"/"+subject] })
	byKey := map[string]Evidence{}
	for _, e := range ev {
		byKey[e.Service+"/"+e.Subject] = e
	}

	var findings []Finding
	lines := map[string]string{}
	for _, sub := range s.Subjects {
		key := sub.Service + "/" + sub.Subject
		e, ok := byKey[key]
		name := fmt.Sprintf("replica %s (%s)", sub.Service, sub.Subject)
		if sub.Install {
			line, f, err := s.judgeInstall(ctx, sub, name, now)
			if err != nil {
				return err
			}
			if f != nil {
				findings = append(findings, *f)
			}
			lines[key] = line
			continue
		}
		if !ok {
			if sub.Every > 0 && !s.Started.IsZero() && now.Sub(s.Started) >= silentFor(sub.Every) {
				findings = append(findings, Finding{Severity: "warn", Code: DriftStale, Service: sub.Service,
					Message: fmt.Sprintf("%s has not been compared with the old pull's copy since Hermes started %s ago", name, ago(now.Sub(s.Started)))})
				lines[key] = fmt.Sprintf("shadow: %s has not been compared yet", name)
			}
			continue
		}
		line, f, err := s.judge(ctx, sub, e, name, now, window)
		if err != nil {
			return err
		}
		if f != nil {
			findings = append(findings, *f)
		}
		lines[key] = line
	}
	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].Service != findings[j].Service {
			return findings[i].Service < findings[j].Service
		}
		return findings[i].Message < findings[j].Message
	})

	s.mu.Lock()
	if s.last == nil {
		s.last = map[string]string{}
	}
	var out []string
	for _, sub := range s.Subjects {
		key := sub.Service + "/" + sub.Subject
		if l, ok := lines[key]; ok && s.last[key] != l {
			s.last[key] = l
			out = append(out, l)
		}
	}
	s.findings = findings
	s.mu.Unlock()
	if s.Logf != nil {
		for _, l := range out {
			s.Logf("hermes: %s", l)
		}
	}
	return nil
}

// judge decides what a subject's evidence says: the line to log (the same text while nothing changes, so it is logged once) and the finding, if any.
func (s *Shadow) judge(ctx context.Context, sub ShadowSubject, e Evidence, name string, now time.Time, window time.Duration) (string, *Finding, error) {
	days := int(window / (24 * time.Hour))
	// A silence outranks the last verdict: the verdict is old.
	if sub.Every > 0 && now.Sub(e.Last) >= silentFor(sub.Every) {
		return fmt.Sprintf("shadow: %s has not been compared for %s", name, ago(now.Sub(e.Last))),
			&Finding{Severity: "warn", Code: DriftStale, Service: sub.Service,
				Message: fmt.Sprintf("%s has not been compared with the old pull's copy for %s (the last comparison was at %s)", name, ago(now.Sub(e.Last)), e.Last.UTC().Format("15:04 UTC"))}, nil
	}
	switch e.LastVerdict {
	case state.VerdictMismatch, state.VerdictError:
		bad := e.LastVerdict
		runs, err := s.State.ReplicaRuns(ctx, sub.Service, sub.Subject, now.Add(-window-24*time.Hour), 500)
		if err != nil {
			return "", nil, err
		}
		since, summary := streak(runs, bad)
		code, what := DriftMismatch, "does not match the old pull's copy"
		line := fmt.Sprintf("shadow: %s does not match the standby (since %s)", name, since.UTC().Format("15:04 UTC"))
		if bad == state.VerdictError {
			code, what = DriftGap, "could not be compared with the old pull's copy"
			line = fmt.Sprintf("shadow: %s could not be compared (since %s)", name, since.UTC().Format("15:04 UTC"))
		}
		if now.Sub(since) < persistFor(sub.Every) {
			return line, nil, nil
		}
		msg := fmt.Sprintf("%s %s: for %s, since %s", name, what, ago(now.Sub(since)), since.UTC().Format("2006-01-02 15:04 UTC"))
		if summary != "" {
			msg += "; " + summary
		}
		return line, &Finding{Severity: "warn", Code: code, Service: sub.Service, Message: msg}, nil
	}
	if e.Ready {
		return fmt.Sprintf("shadow: %s is ready: it has matched the standby for %s", name, ago(e.CleanFor)), nil, nil
	}
	day := min(int(e.CleanFor/(24*time.Hour))+1, days)
	return fmt.Sprintf("shadow: %s matches the standby (day %d of %d)", name, day, days), nil, nil
}

// installStale is how long a standby copy may go without being refreshed before it is a finding: the old pulls alerted after 20 minutes at a five minute
// schedule.
func installStale(every time.Duration) time.Duration {
	return max(20*time.Minute, 3*every+5*time.Minute)
}

// judgeInstall judges a subject Hermes installs: refreshed lately (a run that installed it, or found it already current) is well; otherwise the standby is
// going out of date, and the finding says since when and what the latest attempt said.
func (s *Shadow) judgeInstall(ctx context.Context, sub ShadowSubject, name string, now time.Time) (string, *Finding, error) {
	where := name
	if sub.Host != "" {
		where = fmt.Sprintf("%s on %s", name, sub.Host)
	}
	if sub.Quiet != nil && sub.Quiet() {
		return fmt.Sprintf("shadow: %s is not refreshed now (this host serves the standby copies, or the kill switch is set)", where), nil, nil
	}
	runs, err := s.State.ReplicaRuns(ctx, sub.Service, sub.Subject, now.Add(-24*time.Hour), 100)
	if err != nil {
		return "", nil, err
	}
	var lastOK time.Time
	latest := ""
	for i, r := range runs { // newest first
		if i == 0 {
			latest = r.Verdict + ": " + r.Summary
		}
		if r.Verdict == state.VerdictInstalled {
			lastOK = r.Started
			break
		}
	}
	limit := installStale(sub.Every)
	switch {
	case !lastOK.IsZero() && now.Sub(lastOK) < limit:
		return fmt.Sprintf("shadow: %s is kept current by Hermes", where), nil, nil
	case lastOK.IsZero() && (s.Started.IsZero() || now.Sub(s.Started) < limit):
		return fmt.Sprintf("shadow: %s has not been installed yet", where), nil, nil
	}
	reason := fmt.Sprintf("out of date: not refreshed for %s", ago(now.Sub(lastOK)))
	if lastOK.IsZero() {
		reason = fmt.Sprintf("out of date: not refreshed since Hermes started %s ago", ago(now.Sub(s.Started)))
	} else {
		reason += fmt.Sprintf(" (the last refresh was at %s)", lastOK.UTC().Format("2006-01-02 15:04 UTC"))
	}
	if latest != "" {
		reason += "; the latest attempt: " + latest
	}
	return fmt.Sprintf("shadow: %s is going out of date (not refreshed since %s)", where, lastOK.UTC().Format("15:04 UTC")),
		&Finding{Severity: "warn", Code: DriftStandby, Service: sub.Service, Message: where + " is " + reason, Subject: sub.Subject, Reason: reason}, nil
}

// Problems are the lines for /problems, "standby <service>/<subject> <reason>" (the status page's "kind name reason"): the standby copies that are going out of
// date. The evidence findings stay in the drift view.
func (s *Shadow) Problems() []string {
	var out []string
	for _, f := range s.Findings() {
		if f.Code == DriftStandby {
			out = append(out, fmt.Sprintf("standby %s/%s %s", f.Service, f.Subject, f.Reason))
		}
	}
	return out
}

// streak finds where the run of the latest verdict began (runs are newest first) and what the newest one said.
func streak(runs []state.ReplicaRun, verdict string) (since time.Time, summary string) {
	for i, r := range runs {
		if r.Verdict != verdict {
			break
		}
		since = r.Started
		if i == 0 {
			summary = r.Summary
		}
	}
	return since, summary
}
