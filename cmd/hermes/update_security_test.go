// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// A security notice is fixed once none of its advisories covers a version that runs, and not before a run could tell.
func TestASecurityNoticeIsFixedOnceItsAdvisoriesAreGone(t *testing.T) {
	adv := func(ids ...string) (out []update.Advisory) {
		for _, id := range ids {
			out = append(out, update.Advisory{ID: id, Severity: "high", Summary: "a hole", URL: "https://x/" + id, Fixed: "2.0.0"})
		}
		return out
	}
	taken := adv("GHSA-a", "GHSA-b")
	for i := range taken {
		taken[i].Taken = true
	}
	chat := func(a []update.Advisory) update.HomeItem {
		return update.HomeItem{Service: "chat", Compose: "api", Ref: "chat:1.0.0", Action: update.HomeCurrent, Current: "1.0.0", Advisories: a}
	}
	unchecked := chat(nil)
	unchecked.Unchecked = "its security advisories: no answer"
	unknown := chat(nil)
	unknown.Action = update.HomeUnknown
	updates := chat(taken)
	updates.Action, updates.Candidate, updates.InRange, updates.To = update.HomeUpdate, "2.0.0", true, "chat:2.0.0"
	for name, c := range map[string]struct {
		next     []update.HomeItem // the next run's plan
		outcome  string            // how the next run's update of it ended, when it applies
		extra    *state.Run        // replaces the first run's record: what else its message told of
		wantOpen bool
	}{
		"gone":                          {next: []update.HomeItem{chat(nil)}},
		"one is left":                   {next: []update.HomeItem{chat(adv("GHSA-b"))}, wantOpen: true},
		"only another one":              {next: []update.HomeItem{chat(adv("GHSA-c"))}},
		"not checked":                   {next: []update.HomeItem{unchecked}, wantOpen: true},
		"the registry does not answer":  {next: []update.HomeItem{unknown}, wantOpen: true},
		"not in the plan":               {next: []update.HomeItem{taskJoplin}, wantOpen: true},
		"no plan":                       {wantOpen: true},
		"the update that fixes it runs": {next: []update.HomeItem{updates}, outcome: state.ItemDone},
		"the update that fixes it is rolled back": {next: []update.HomeItem{updates}, outcome: state.ItemFailed, wantOpen: true},
		"it also told of a failed update": {next: []update.HomeItem{chat(nil)}, wantOpen: true,
			extra: &state.Run{Applied: true, Status: state.StatusFailed, Items: []state.Item{{ID: "x", Outcome: state.ItemFailed, Error: "no"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			g := newTaskRig(t)
			g.t.quiet = true
			now := time.Now()
			g.t.now = func() time.Time { return now }
			var title string
			g.t.send = func(ctx context.Context, severity, ttl, body string) error {
				if title == "" {
					title = ttl
				}
				_, err := g.t.db.RecordNotify(ctx, state.NotifyMessage{Created: now, Source: "atlas/update", Severity: severity, Title: ttl, Body: body, Status: state.NotifyDelivered})
				return err
			}
			first := state.Run{Status: state.StatusOK}
			if c.extra != nil {
				first = *c.extra
			}
			g.t.planR = &updateReport{Plans: []update.HomePlan{{Home: "atlas", Items: []update.HomeItem{chat(adv("GHSA-a", "GHSA-b"))}}}}
			g.t.Report(ctx, first)
			if !strings.Contains(title, "2 to update for security") {
				t.Fatalf("title %q", title)
			}
			fixed := func() bool {
				t.Helper()
				h, err := digest.Collect(ctx, g.t.db, "atlas", now.Add(-48*time.Hour), now.Add(time.Minute), nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, n := range h.Notifications {
					if n.Title == title {
						return n.Fixed
					}
				}
				t.Fatalf("the notice is not in the history: %+v", h.Notifications)
				return false
			}
			if fixed() {
				t.Fatal("fixed while its advisories apply")
			}
			now = now.Add(24 * time.Hour)
			run := state.Run{Status: state.StatusOK}
			g.t.planR = nil
			if c.next != nil {
				g.t.planR = &updateReport{Plans: []update.HomePlan{{Home: "atlas", Items: c.next}}}
			}
			if c.outcome != "" {
				run.Applied, run.Items = true, []state.Item{{ID: itemLabel(updates), Outcome: c.outcome}}
			}
			g.t.Report(ctx, run)
			if got := fixed(); got == c.wantOpen {
				t.Errorf("fixed %v, want %v", got, !c.wantOpen)
			}
		})
	}
}

// The record follows the real runner's runs, and is dropped when no history reaches back to the notice any more.
func TestSecurityNoticesAreForgottenAfterTheHistory(t *testing.T) {
	ctx := context.Background()
	g := newTaskRig(t)
	g.t.quiet = true
	now := time.Now()
	g.t.now = func() time.Time { return now }
	hole := update.HomeItem{Service: "chat", Compose: "api", Action: update.HomeCurrent, Current: "1", Advisories: []update.Advisory{{ID: "GHSA-a", Severity: "high"}}}
	g.plans = []update.HomePlan{{Home: "atlas", Items: []update.HomeItem{hole}}}
	if _, err := g.runner(t, manifest.ModeDryRun).Run(ctx, "update", tasks.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := g.t.securityNotices(ctx, state.Run{}); len(n) != 1 || len(n[0].Open) != 1 {
		t.Fatalf("after the run: %+v", n)
	}
	now = now.Add(digest.MaxWindow + time.Hour)
	if n := g.t.securityNotices(ctx, state.Run{}); len(n) != 0 {
		t.Errorf("kept too long: %+v", n)
	}
}
