// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"path/filepath"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/composecheck"
)

func TestComposeWatch(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	var current []composecheck.Finding
	var sent []string
	w := &composeWatch{
		check: func() ([]composecheck.Finding, error) { return current, nil },
		path:  filepath.Join(t.TempDir(), "compose-check.json"), now: func() time.Time { return now },
		logf: t.Logf, notify: func(title, body string) { sent = append(sent, title) }, self: "atlas",
	}
	e := func(rule, project string) composecheck.Finding {
		return composecheck.Finding{Rule: rule, Level: "error", Project: project, Detail: "d"}
	}

	// First run: the errors already there are the baseline, not news.
	current = []composecheck.Finding{e("S2", "wakapi"), {Rule: "S4", Level: "warn", Project: "memos", Service: "memos"}}
	w.once()
	if len(sent) != 0 {
		t.Fatalf("the baseline was notified: %v", sent)
	}
	ds := w.drift()
	if len(ds) != 2 || ds[0].Code != "compose:S2" || ds[0].Severity != catalog.Warn || ds[1].Severity != catalog.Info || ds[1].Container != "memos" {
		t.Fatalf("drift: %+v", ds)
	}

	// A new error: one notice.
	current = append(current, e("S1", "vaultwarden"))
	w.once()
	if len(sent) != 1 {
		t.Fatalf("want one notice, got %v", sent)
	}

	// Another new one the same day waits; the next day it is sent.
	current = append(current, e("K1", "opengist"))
	now = now.Add(time.Hour)
	w.once()
	if len(sent) != 1 {
		t.Fatalf("a second notice the same day: %v", sent)
	}
	now = now.Add(24 * time.Hour)
	w.once()
	if len(sent) != 2 {
		t.Fatalf("the waiting error was not sent the next day: %v", sent)
	}

	// A restart (a new watch on the same file) does not tell again; nothing new, nothing sent.
	w2 := &composeWatch{check: w.check, path: w.path, now: w.now, logf: w.logf, notify: w.notify, self: w.self}
	w2.once()
	if len(sent) != 2 {
		t.Fatalf("a restart notified again: %v", sent)
	}

	// Fixed, then back two days later: news again.
	current = current[:1]
	w.once()
	current = append(current, e("S1", "vaultwarden"))
	now = now.Add(48 * time.Hour)
	w.once()
	if len(sent) != 3 {
		t.Fatalf("an error that came back was not notified: %v", sent)
	}
}
