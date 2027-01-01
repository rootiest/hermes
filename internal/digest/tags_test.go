// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package digest

import (
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestWhatHermesKnowsIsFixed(t *testing.T) {
	early, late := t0.Add(-48*time.Hour), t0.Add(-time.Hour)
	upd := func(at time.Time, outcome, err string) state.Run {
		r := state.Run{Task: "update", Applied: true, Started: at, Status: state.StatusOK, Items: []state.Item{{ID: "gitea", Reason: "1 -> 2", Outcome: outcome, Error: err}}}
		if err != "" {
			r.Status = state.StatusFailed
		}
		return r
	}
	for name, c := range map[string]struct {
		h    History
		want string // the tag of the one issue
	}{
		"an alert that no longer holds":    {History{Notifications: []Note{{Created: early, Severity: "warn", Title: "x", Fixed: true}}}, Fixed},
		"an alert nothing is known of":     {History{Notifications: []Note{{Created: early, Severity: "warn", Title: "x"}}}, Broken},
		"one of two with a title holds":    {History{Notifications: []Note{{Created: early, Severity: "warn", Title: "x"}, {Created: late, Severity: "warn", Title: "x", Fixed: true}}}, Broken},
		"a task that works again":          {History{Runs: []state.Run{{Task: "prune", Started: early, Status: state.StatusFailed}}, Healthy: []string{"prune"}}, Fixed},
		"a task that still fails":          {History{Runs: []state.Run{{Task: "prune", Started: early, Status: state.StatusFailed}}}, Broken},
		"an update that worked later":      {History{Runs: []state.Run{upd(early, state.ItemFailed, "rolled-back: x"), upd(late, state.ItemDone, "")}}, Fixed},
		"an update that worked before":     {History{Runs: []state.Run{upd(early, state.ItemDone, ""), upd(late, state.ItemFailed, "x")}}, Broken},
		"a failover that moved back":       {History{Failover: []state.FailoverEvent{{Group: "a", At: early, Kind: "promote", Detail: "the promote plan is done"}, {Group: "a", At: late, Kind: "failback", Detail: "the failback plan is done"}}}, Fixed},
		"a failback that left a part down": {History{Failover: []state.FailoverEvent{{Group: "a", At: late, Kind: "failback", Detail: "the failback plan is done, degraded: not started: x"}}}, Broken},
	} {
		rep := render(c.h)
		n := 0
		for _, l := range rep.Lines {
			if l.ID == "" {
				continue
			}
			n++
			if l.State != c.want || !strings.HasPrefix(l.Text, "["+c.want+"] ") {
				t.Errorf("%s: %+v, want %s", name, l, c.want)
			}
		}
		if n == 0 || rep.Clean != (c.want == Fixed) {
			t.Errorf("%s: %d issues, clean %v: only what is broken counts", name, n, rep.Clean)
		}
	}
}

func TestWhatTheOwnerSaysOfAnIssue(t *testing.T) {
	at := t0.Add(-time.Hour)
	id := IssueID("atlas", "x")
	get := func(sev string, tag Tag) Report {
		return Render(Input{Now: t0, Tags: map[string]Tag{id: tag}, Histories: []*History{{Host: "atlas", Notifications: []Note{{Created: at, Severity: sev, Title: "x"}}}}})
	}
	for name, c := range map[string]struct {
		sev  string
		tag  Tag
		want string
	}{
		"fixed":                        {"warn", Tag{State: Fixed, At: t0}, Fixed},
		"fixed, and it happened again": {"warn", Tag{State: Fixed, At: at.Add(-time.Hour)}, Broken},
		"critical can be fixed":        {"critical", Tag{State: Fixed, At: t0}, Fixed},
		"ignored":                      {"warn", Tag{State: Ignored, At: at, Until: t0.Add(time.Hour)}, Ignored},
		"ignored until before now":     {"warn", Tag{State: Ignored, At: at, Until: t0.Add(-time.Minute)}, Broken},
		"ignored, and critical by now": {"critical", Tag{State: Ignored, At: at, Until: t0.Add(time.Hour)}, Broken},
	} {
		if rep := get(c.sev, c.tag); rep.Lines[0].State != c.want {
			t.Errorf("%s: %+v, want %s", name, rep.Lines[0], c.want)
		}
	}
	if rep := get("warn", Tag{State: Ignored, Until: t0.Add(time.Hour)}); rep.Summary != "All clean · 1 ignored" || !strings.Contains(rep.Body, "All clean, 1 ignored; 0 updated") {
		t.Errorf("%q\n%s", rep.Summary, rep.Body)
	}
}

func TestAnIssueKeepsItsID(t *testing.T) {
	if IssueID("a", "disk low: 5.0 GB free (3 errors)") != IssueID("a", "disk low: 4.2 GB free (11 errors)") {
		t.Error("counts and sizes are not part of what an issue is")
	}
	if IssueID("a", "node1 down") == IssueID("a", "node2 down") || IssueID("a", "x") == IssueID("b", "x") {
		t.Error("another name or host is another issue")
	}
}
