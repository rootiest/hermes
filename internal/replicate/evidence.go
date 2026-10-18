// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"fmt"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Evidence is what the comparisons of one subject say about the exit criterion of M3: a week without a mismatch, with the comparisons actually having run.
type Evidence struct {
	state.ReplicaStat
	CleanSince time.Time     // the last mismatch, or the first comparison when there was none
	CleanFor   time.Duration // zero while the latest comparison is a mismatch
	ReadyAt    time.Time     // when the clean stretch reaches the window, if nothing goes wrong; zero while the latest comparison is a mismatch
	Expected   int           // how many comparisons the window should hold at the schedule's interval (0: not known)
	Ready      bool
	Why        string // what stands in the way of Ready, or "" when it is
}

// Criteria for Ready: the clean stretch must cover the window, errors (gaps in the evidence) must be few, and a known schedule must have been kept.
const (
	maxErrorShare = 0.10
	minCoverage   = 0.80
)

// Assess judges each subject's statistics against a window (a week for M3). interval gives how often a subject is compared, or zero when it is not known.
func Assess(stats []state.ReplicaStat, now time.Time, window time.Duration, interval func(service, subject string) time.Duration) []Evidence {
	out := make([]Evidence, 0, len(stats))
	for _, s := range stats {
		e := Evidence{ReplicaStat: s, CleanSince: s.First}
		if !s.LastMismatch.IsZero() {
			e.CleanSince = s.LastMismatch
		}
		if s.LastVerdict != state.VerdictMismatch {
			e.CleanFor = now.Sub(e.CleanSince)
			e.ReadyAt = e.CleanSince.Add(window)
		}
		if interval != nil {
			if iv := interval(s.Service, s.Subject); iv > 0 {
				e.Expected = int(window / iv)
			}
		}
		switch {
		case s.LastVerdict == state.VerdictMismatch:
			e.Why = fmt.Sprintf("the latest comparison is a mismatch (%s ago)", ago(now.Sub(s.LastMismatch)))
		case e.CleanFor < window:
			e.Why = fmt.Sprintf("clean for %s of %s", ago(e.CleanFor), ago(window))
		case float64(s.Errors) > maxErrorShare*float64(s.Runs):
			e.Why = fmt.Sprintf("%d of %d comparisons could not be made", s.Errors, s.Runs)
		case e.Expected > 0 && float64(s.Runs) < minCoverage*float64(e.Expected):
			e.Why = fmt.Sprintf("only %d comparisons of the %d the schedule gives", s.Runs, e.Expected)
		default:
			e.Ready = true
		}
		out = append(out, e)
	}
	return out
}

// ago says how long in a few words: "5 min", "3 h", "2 d 4 h".
func ago(d time.Duration) string {
	switch {
	case d < 0:
		return "0 min"
	case d < 90*time.Minute:
		return fmt.Sprintf("%d min", int(d.Round(time.Minute).Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Round(time.Hour).Hours()))
	}
	days := int(d.Hours()) / 24
	if h := int(d.Hours()) % 24; h > 0 {
		return fmt.Sprintf("%d d %d h", days, h)
	}
	return fmt.Sprintf("%d d", days)
}
