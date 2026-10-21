// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var now0 = time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)

const week = 7 * 24 * time.Hour

func stat(runs, errs int, firstAgo, lastMismatchAgo time.Duration, last string) state.ReplicaStat {
	s := state.ReplicaStat{Service: "gitea", Subject: "gitea.db", Kind: "sqlite", Runs: runs, Errors: errs, Matches: runs - errs, First: now0.Add(-firstAgo), LastVerdict: last}
	if lastMismatchAgo > 0 {
		s.LastMismatch = now0.Add(-lastMismatchAgo)
		s.LastLasting = s.LastMismatch // a mismatch that did not go away at the next comparison
		s.Mismatches = 1
		s.Matches--
	}
	return s
}

func assess(s state.ReplicaStat, every time.Duration) Evidence {
	var iv func(string, string) time.Duration
	if every > 0 {
		iv = func(string, string) time.Duration { return every }
	}
	return Assess([]state.ReplicaStat{s}, now0, week, iv)[0]
}

func TestAWeekWithoutAMismatchIsReady(t *testing.T) {
	e := assess(stat(2000, 0, 8*24*time.Hour, 0, state.VerdictMatch), 5*time.Minute)
	if !e.Ready || e.Why != "" || e.CleanFor < week || e.Expected != 2016 {
		t.Errorf("%+v", e)
	}
	// An old mismatch more than a week ago does not count.
	e = assess(stat(2000, 0, 20*24*time.Hour, 8*24*time.Hour, state.VerdictMatch), 5*time.Minute)
	if !e.Ready || !e.CleanSince.Equal(now0.Add(-8*24*time.Hour)) {
		t.Errorf("clean since the last mismatch: %+v", e)
	}
}

func TestWhatStandsInTheWayOfReady(t *testing.T) {
	for name, c := range map[string]struct {
		s     state.ReplicaStat
		every time.Duration
		want  string
	}{
		"the latest comparison is a mismatch": {stat(500, 0, 9*24*time.Hour, 3*time.Hour, state.VerdictMismatch), 5 * time.Minute, "latest comparison is a mismatch (3 h ago)"},
		"a mismatch less than a week ago":     {stat(500, 0, 9*24*time.Hour, 2*24*time.Hour, state.VerdictMatch), 5 * time.Minute, "clean for 2 d of 7 d"},
		"too little time":                     {stat(100, 0, 26*time.Hour, 0, state.VerdictMatch), 5 * time.Minute, "clean for 26 h of 7 d"},
		"too many errors":                     {stat(2000, 300, 8*24*time.Hour, 0, state.VerdictMatch), 5 * time.Minute, "300 of 2000 comparisons could not be made"},
		"it did not run often enough":         {stat(800, 0, 8*24*time.Hour, 0, state.VerdictMatch), 5 * time.Minute, "only 800 comparisons of the 2016"},
	} {
		e := assess(c.s, c.every)
		if e.Ready || !strings.Contains(e.Why, c.want) {
			t.Errorf("%s: ready %v, why %q, want it to contain %q", name, e.Ready, e.Why, c.want)
		}
	}
	// A mismatch resets the clean time to zero while it is the latest.
	if e := assess(stat(500, 0, 9*24*time.Hour, time.Hour, state.VerdictMismatch), 0); e.CleanFor != 0 {
		t.Errorf("clean for: %v", e.CleanFor)
	}
	// Without a known schedule the coverage cannot be judged, and is not.
	if e := assess(stat(50, 0, 8*24*time.Hour, 0, state.VerdictMatch), 0); !e.Ready || e.Expected != 0 {
		t.Errorf("no schedule: %+v", e)
	}
	// The boundaries: exactly the allowed share of errors and exactly the least coverage are fine.
	if e := assess(stat(1000, 100, 8*24*time.Hour, 0, state.VerdictMatch), 0); !e.Ready {
		t.Errorf("10%% errors is allowed: %+v", e)
	}
	if e := assess(stat(1000, 101, 8*24*time.Hour, 0, state.VerdictMatch), 0); e.Ready {
		t.Errorf("more than 10%% errors is not: %+v", e)
	}
	if e := assess(stat(1613, 0, 8*24*time.Hour, 0, state.VerdictMatch), 5*time.Minute); !e.Ready { // 0.8 * 2016 = 1612.8
		t.Errorf("80%% coverage is enough: %+v", e)
	}
	if e := assess(stat(1612, 0, 8*24*time.Hour, 0, state.VerdictMatch), 5*time.Minute); e.Ready {
		t.Errorf("under 80%% is not: %+v", e)
	}
}

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{-time.Hour: "0 min", 5 * time.Minute: "5 min", 89 * time.Minute: "89 min", 2 * time.Hour: "2 h", 47 * time.Hour: "47 h",
		50 * time.Hour: "2 d 2 h", 7 * 24 * time.Hour: "7 d", 3*24*time.Hour + 5*time.Hour: "3 d 5 h"} {
		if got := ago(d); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestTheBoundariesAreInclusive(t *testing.T) {
	window := 1000 * time.Minute
	iv := func(string, string) time.Duration { return time.Minute }
	mk := func(runs int, firstAgo time.Duration) state.ReplicaStat {
		return state.ReplicaStat{Service: "s", Subject: "x", Kind: "sqlite", Runs: runs, Matches: runs, First: now0.Add(-firstAgo), LastVerdict: state.VerdictMatch}
	}
	if e := Assess([]state.ReplicaStat{mk(800, window)}, now0, window, iv)[0]; !e.Ready {
		t.Errorf("exactly the window, exactly 80%% of the expected runs: %+v", e)
	}
	if e := Assess([]state.ReplicaStat{mk(799, window)}, now0, window, iv)[0]; e.Ready {
		t.Errorf("one run short of 80%%: %+v", e)
	}
	if e := Assess([]state.ReplicaStat{mk(800, window-time.Second)}, now0, window, iv)[0]; e.Ready {
		t.Errorf("a second short of the window: %+v", e)
	}
}

// A mismatch that went away at the next comparison is a live table that changed between the two copies, not a copy that is wrong: it does not restart the
// clean stretch, but it is counted, and too many of them say the comparison is not holding still.
func TestAMismatchThatWentAwayDoesNotRestartTheCleanStretch(t *testing.T) {
	s := stat(2000, 0, 8*24*time.Hour, 0, state.VerdictMatch)
	s.Mismatches, s.Matches, s.Transient = 3, s.Matches-3, 3
	s.LastMismatch = now0.Add(-time.Hour) // the latest mismatch was an hour ago, and went away
	e := assess(s, 5*time.Minute)
	if !e.Ready || !e.CleanSince.Equal(s.First) {
		t.Errorf("three transient mismatches in 2000 comparisons: %+v", e)
	}
	// the same, but the last one did not go away
	s.LastLasting = s.LastMismatch
	if e := assess(s, 5*time.Minute); e.Ready || !strings.Contains(e.Why, "clean for 60 min of 7 d") {
		t.Errorf("a lasting mismatch an hour ago: %+v", e)
	}
	// more than 2% of the comparisons: not holding still
	s = stat(2000, 0, 8*24*time.Hour, 0, state.VerdictMatch)
	s.Mismatches, s.Matches, s.Transient = 41, s.Matches-41, 41
	s.RecentRuns, s.RecentTransient = 288, 41 // a bad day
	e = assess(s, 5*time.Minute)
	if e.Ready || !strings.Contains(e.Why, "41 of the last 288 comparisons (24 h) were a mismatch that went away at the next one") {
		t.Errorf("flapping: %+v", e)
	}
	// exactly 2% of the recent runs is allowed
	s.RecentRuns, s.RecentTransient = 300, 6
	if e := assess(s, 5*time.Minute); !e.Ready {
		t.Errorf("2%% is allowed: %+v", e)
	}
	// noise from before the lookback does not count: lots of transient mismatches overall, none lately
	s.RecentRuns, s.RecentTransient = 288, 0
	if e := assess(s, 5*time.Minute); !e.Ready {
		t.Errorf("old noise: %+v", e)
	}
	// one or two odd comparisons are not a pattern, however few runs there were
	s.RecentRuns, s.RecentTransient = 20, 2
	if e := assess(s, 5*time.Minute); !e.Ready {
		t.Errorf("two in 20: %+v", e)
	}
	s.RecentRuns, s.RecentTransient = 20, 3
	if e := assess(s, 5*time.Minute); e.Ready {
		t.Errorf("three in 20 is a pattern: %+v", e)
	}
}

func TestTheDefaultWindowIsThreeDays(t *testing.T) {
	if DefaultWindow != 72*time.Hour {
		t.Errorf("the window the owner chose on 2026-10-21 is 72 hours: %v", DefaultWindow)
	}
	if got := (&Shadow{}).window(); got != DefaultWindow {
		t.Errorf("the shadow uses it unless told otherwise: %v", got)
	}
}
