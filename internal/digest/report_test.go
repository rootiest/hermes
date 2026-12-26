// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package digest

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var t0 = time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)

func render(h History) Report {
	h.Host, h.Since, h.Until = "atlas", t0.Add(-7*24*time.Hour), t0
	return Render(Input{Now: t0, Histories: []*History{&h}})
}

func TestWhatMakesAWeekUnclean(t *testing.T) {
	at := t0.Add(-time.Hour)
	upd := func(items ...state.Item) state.Run {
		return state.Run{Task: "update", Applied: true, Started: at, Status: state.StatusOK, Items: items}
	}
	bad := upd(state.Item{ID: "gitea", Reason: "1 -> 2", Outcome: state.ItemFailed, Error: "rolled-back: unhealthy"})
	bad.Status = state.StatusFailed
	drill := func(kind, detail string) state.FailoverEvent {
		return state.FailoverEvent{Group: "a", At: at, Kind: kind, Detail: detail}
	}
	for name, c := range map[string]struct {
		h     History
		title string // after the date
		body  string
	}{
		"updates that went well": {History{Runs: []state.Run{upd(state.Item{ID: "memos", Reason: "1 -> 2", Outcome: state.ItemDone})}}, "all clean", "updated memos: 1 -> 2"},
		"a tag rebuilt every night is one line": {History{Runs: []state.Run{upd(state.Item{ID: "molly", Reason: "a new image", Outcome: state.ItemDone}),
			upd(state.Item{ID: "molly", Reason: "a new image", Outcome: state.ItemDone})}}, "all clean", "updated molly: a new image (2 times)"},
		"a rollback is told once, not also as a failed run or by its alert": {History{Runs: []state.Run{bad}, Notifications: []Note{
			{Created: at, Source: "atlas/update", Severity: "warn", Title: "Updates on atlas: 1 rolled back", Status: "delivered"}}}, "1 rollback", "ROLLED BACK gitea: 1 -> 2: unhealthy"},
		"a restart that interrupted a task is not an issue (hermes #366)": {History{Runs: []state.Run{{Task: "update", Applied: true, Started: at, Status: state.StatusInterrupted,
			Error: "interrupted: hermes was stopped while the run was applying; the next run takes what it did not reach"}}}, "all clean", ""},
		"repeats are one issue": {History{Notifications: []Note{{Created: at, Severity: "warn", Key: "k", Title: "backup failed", Status: "delivered"},
			{Created: at, Severity: "warn", Key: "k", Title: "backup failed", Status: "suppressed", SuppressedCount: 1}}}, "1 issue", "(2 times"},
		"the digest's own push":             {History{Notifications: []Note{{Created: at, Source: "heracles/digest", Severity: "warn", Title: "Weekly digest: 1 issue", Status: "delivered"}}}, "all clean", ""},
		"a deploy waiting for its approval": {History{Notifications: []Note{{Created: at, Source: "heracles/release", Severity: "warn", Title: "Approve deploy v1.2.3", Status: "delivered"}}}, "all clean", ""},
		"an approval request that never arrived": {History{Notifications: []Note{{Created: at, Source: "heracles/release", Severity: "warn", Title: "Approve deploy v1.2.3", Status: "failed"}}},
			"1 lost notification", "Approve deploy v1.2.3 (failed)"},
		"a message that never arrived":    {History{Notifications: []Note{{Created: at, Severity: "notice", Title: "hello", Status: "expired"}}}, "1 lost notification", "hello (expired)"},
		"an open problem":                 {History{Problems: []string{"disk 95% full"}}, "1 issue", "disk 95% full"},
		"a real failover":                 {History{Failover: []state.FailoverEvent{drill("promote", "the promote plan is done")}}, "1 issue", "the promote plan is done"},
		"a word like drill hides nothing": {History{Notifications: []Note{{Created: at, Severity: "warn", Title: "restore drill failed", Status: "delivered"}}}, "1 issue", "restore drill failed"},
		"a drill": {History{Failover: []state.FailoverEvent{drill("drill", "drill mode: the checks see the home as down (until 15:04 UTC)"), drill("promote", "the promote plan is done")},
			Notifications: []Note{{Created: at, Severity: "critical", Title: "DRILL: group a failover request", Status: "delivered"}}}, "all clean", "**Drills**\n- atlas: group a failover request"},
		"a move after the drill ended": {History{Failover: []state.FailoverEvent{drill("drill", "drill mode: the checks see the home as down (until 15:04 UTC)"),
			drill("drill", "drill mode expired: the real checks judge the group again"), drill("promote", "the promote plan is done")}}, "1 issue", ""},
		"a move after drill end": {History{Failover: []state.FailoverEvent{drill("drill", "drill mode: the checks see the home as down (until 15:04 UTC)"),
			drill("drill", "drill mode ended: the real checks judge the group again"), drill("promote", "the promote plan is done")}}, "1 issue", ""},
	} {
		rep := render(c.h)
		if !strings.EqualFold(rep.Summary, c.title) || rep.Clean != (c.title == "all clean") || (rep.PushTitle == "") != rep.Clean {
			t.Errorf("%s: %q (clean %v, push %q), want %q", name, rep.Summary, rep.Clean, rep.PushTitle, c.title)
		}
		if !strings.Contains(rep.Body, c.body) {
			t.Errorf("%s: the body lacks %q:\n%s", name, c.body, rep.Body)
		}
	}
}

// The subject starts with what matters, so a list that cuts it short still shows it.
func TestTheSubjectSaysTheWeekAtAGlance(t *testing.T) {
	run := state.Run{Task: "update", Applied: true, Started: t0, Status: state.StatusFailed, Items: []state.Item{{ID: "a", Outcome: state.ItemDone}, {ID: "b", Outcome: state.ItemDone},
		{ID: "c", Outcome: state.ItemFailed, Error: "rolled-back: x"}}}
	if got := render(History{Runs: []state.Run{run}, Problems: []string{"p", "q"}}); got.Title != "2026-12-07 (2⚠|1↺|2⟳) - Summary" || got.Summary != "2 issues · 1 rollback" {
		t.Errorf("%q %q", got.Title, got.Summary)
	}
	if got := render(History{}); got.Title != "2026-12-07 (✓) - Summary" {
		t.Errorf("%q", got.Title)
	}
}

func TestALongDigestIsCutShortAndSaysSo(t *testing.T) {
	var h History
	for i := 0; i < 2000; i++ {
		h.Problems = append(h.Problems, fmt.Sprintf("problem number %d", i))
	}
	if rep := render(h); len(rep.Body) > 16<<10 || !strings.Contains(rep.Body, "more lines left out") {
		t.Errorf("%d bytes", len(rep.Body))
	}
}

func TestOnlyWhatCountsIsListedAsAnIssue(t *testing.T) {
	run := state.Run{Task: "update", Applied: true, Started: t0, Status: state.StatusFailed, Items: []state.Item{{ID: "c", Outcome: state.ItemFailed, Error: "rolled-back: x"}}}
	got := render(History{Runs: []state.Run{run}, Notifications: []Note{
		{Created: t0, Source: "atlas/update", Severity: "warn", Title: "Updates on atlas: 1 rolled back", Status: "delivered"},
		{Created: t0, Severity: "critical", Title: "DRILL: group a failover request", Status: "delivered"}}})
	for _, l := range got.Lines {
		if l.Section == SecIssues {
			t.Errorf("listed as an issue, counted as none: %+v", l)
		}
	}
	if got.Summary != "1 rollback" || !strings.Contains(got.Body, "Updates on atlas: 1 rolled back") {
		t.Errorf("%q\n%s", got.Summary, got.Body)
	}
}
