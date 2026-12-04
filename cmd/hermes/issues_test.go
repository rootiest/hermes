// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
)

func TestIssuesAreTagged(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	d := &tasks.FleetDigest{Hosts: []string{"atlas"}, State: db, OnDemand: true, Fetch: func(_ context.Context, h string, since time.Time) (*digest.History, error) {
		at := time.Now().Add(-time.Hour)
		return &digest.History{Host: h, Since: since, Until: time.Now(), Problems: []string{"disk low"}, Notifications: []digest.Note{
			{Created: at, Severity: "warn", Title: "images differ"}, {Created: at, Severity: "critical", Title: "site down"}, {Created: at, Severity: "warn", Title: "gone", Fixed: true}}}, nil
	}}
	cmd := func(st string, ids ...string) (int, string) {
		var out bytes.Buffer
		return issuesCmd(d, st, ids, time.Hour, &out, &out), out.String()
	}
	now, warn, crit, gone := digest.IssueID("atlas", "disk low"), digest.IssueID("atlas", "images differ"), digest.IssueID("atlas", "site down"), digest.IssueID("atlas", "gone")
	for _, c := range []struct {
		st, id string
		code   int
		says   string
	}{
		{digest.Ignored, warn, 0, "images differ"},
		{digest.Ignored, crit, 1, "critical"},
		{digest.Fixed, crit, 0, "site down"},
		{digest.Fixed, now, 1, "still reports it"},
		{digest.Ignored, now, 0, "disk low"},
		{digest.Broken, gone, 1, "no longer holds"},
		{digest.Fixed, "ffffff", 1, "no such issue"},
	} {
		if code, out := cmd(c.st, c.id); code != c.code || !strings.Contains(out, c.says) {
			t.Errorf("%s %s: %d %s", c.st, c.id, code, out)
		}
	}
	states := func() string {
		_, out := cmd("")
		var s []string
		for _, l := range strings.Split(out, "\n")[1:] {
			if f := strings.Fields(l); len(f) > 1 {
				s = append(s, f[1])
			}
		}
		return strings.Join(s, " ")
	}
	if got := states(); got != "Ignored Ignored Fixed Fixed" {
		t.Errorf("%s", got)
	}
	if code, out := cmd(digest.Broken, warn, crit); code != 0 || states() != "Ignored Broken Broken Fixed" {
		t.Errorf("taken back: %d %s %s", code, out, states())
	}
}

func TestAWarningToldOnceSaysWhetherItHolds(t *testing.T) {
	holds := func() map[string]bool { return map[string]bool{"was": false, "is": true, "still": true} }
	standingAlerts.Store(&holds)
	t.Cleanup(func() { standingAlerts.Store(nil) })
	h := &digest.History{Notifications: []digest.Note{{Title: "was"}, {Title: "is"}, {Title: "other"}}}
	markStanding(h)
	if !h.Notifications[0].Fixed || h.Notifications[1].Fixed || h.Notifications[2].Fixed || strings.Join(h.Problems, ",") != "still" {
		t.Errorf("%+v", h)
	}
}
