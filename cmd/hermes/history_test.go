// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestTheDigestIsSentWithAnEngineOfTheCommandLine(t *testing.T) {
	r := newNotifyRig(t)
	self, none := "h1", ""
	e, db, err := loadNotifyEngine(notifyCommon{manifest: &r.manifest, host: &self, state: &r.state, secrets: &none}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := digestSender(e, self)(context.Background(), "", "notice", "the title", "the body", "fleet-digest", map[string]string{"heading": "H"}); err != nil {
		t.Fatal(err)
	}
	if len(r.bodies) != 1 || !strings.Contains(r.bodies[0], "the body") {
		t.Errorf("%v", r.bodies)
	}
}

func TestTheHistoryCarriesThisHostsProblemsAndHeldUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	task := &updateTask{db: db, now: func() time.Time { return now }, planR: &updateReport{}}
	task.saveHeld(context.Background(), []digestLine{{section: "Updated", text: "a"}, {section: "Held by a check", text: "b"}, {section: "Newer versions outside the range", text: "c"}})
	problems := func(context.Context) []string { return []string{"disk low"} }
	historyProblems.Store(&problems)
	t.Cleanup(func() { historyProblems.Store(nil) })
	h, err := collectHistory(context.Background(), path, "h1", now.Add(-time.Hour), now, currentProblems())
	if err != nil || strings.Join(h.Held, ",") != "b,c" || strings.Join(h.Problems, ",") != "disk low" {
		t.Fatalf("%+v %v", h, err)
	}
	rep := digest.Render(digest.Input{Now: now, Histories: []*digest.History{h}})
	if !strings.Contains(rep.Body, "**"+digest.SecHeld+"**\n- h1: b\n- h1: c") {
		t.Errorf("%s", rep.Body)
	}
	if h, _ = collectHistory(context.Background(), path, "h1", now, now.Add(digest.MaxWindow+time.Hour), nil); len(h.Held) != 0 {
		t.Errorf("a list nothing refreshes is dropped: %v", h.Held)
	}
}
