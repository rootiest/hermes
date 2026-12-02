// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

	// A new error that the next check no longer finds (an edit fixed in minutes): no notice.
	current = append(current, e("K2", "memos"))
	w.once()
	current = current[:1]
	w.once()
	if len(sent) != 0 {
		t.Fatalf("an error found once was notified: %v", sent)
	}

	// A new error: one notice, once a second check finds it too.
	current = append(current, e("S1", "vaultwarden"))
	w.once()
	if len(sent) != 0 {
		t.Fatalf("notified on the first check that found it: %v", sent)
	}
	w.once()
	if len(sent) != 1 {
		t.Fatalf("want one notice, got %v", sent)
	}

	// Another new one the same day waits; the next day it is sent.
	current = append(current, e("K1", "opengist"))
	now = now.Add(time.Hour)
	w.once()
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
	w.once()
	if len(sent) != 3 {
		t.Fatalf("an error that came back was not notified: %v", sent)
	}
}

func TestComposeWatchTrims(t *testing.T) {
	var order, logged []string
	w := &composeWatch{
		trim: func() ([]composecheck.Trimmed, error) {
			order = append(order, "trim")
			return []composecheck.Trimmed{{Project: "hub", File: "catalog.json.20261010120000"}}, nil
		},
		check: func() ([]composecheck.Finding, error) { order = append(order, "check"); return nil, nil },
		path:  filepath.Join(t.TempDir(), "compose-check.json"), now: time.Now,
		logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }, self: "atlas",
	}
	w.once()
	if !slices.Equal(order, []string{"trim", "check"}) {
		t.Fatalf("want trim before the check, got %v", order)
	}
	if !slices.ContainsFunc(logged, func(s string) bool { return strings.Contains(s, "trimmed hub/.bak/catalog.json.20261010120000") }) {
		t.Fatalf("the removed copy is not logged: %v", logged)
	}
	// A check that cannot run still trims first.
	order = nil
	w.check = func() ([]composecheck.Finding, error) { order = append(order, "check"); return nil, fmt.Errorf("boom") }
	w.once()
	if !slices.Equal(order, []string{"trim", "check"}) {
		t.Fatalf("a failing check: got %v", order)
	}
}

func TestComposeTrimCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bak := filepath.Join(home, "docker", "hub", ".bak")
	if err := os.MkdirAll(bak, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 10; i < 13; i++ {
		if err := os.WriteFile(filepath.Join(bak, fmt.Sprintf("catalog.json.202610%02d000000", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out, errb bytes.Buffer
	if code := runCompose([]string{"trim", "--keep", "2", "--dry-run"}, &out, &errb); code != 0 || out.String() != "would remove hub/.bak/catalog.json.20261010000000\n" {
		t.Fatalf("dry run: %d %q %q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := runCompose([]string{"trim", "--keep", "2"}, &out, &errb); code != 0 || out.String() != "removed hub/.bak/catalog.json.20261010000000\n" {
		t.Fatalf("run: %d %q %q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(filepath.Join(bak, "catalog.json.20261010000000")); !os.IsNotExist(err) {
		t.Fatalf("the oldest copy is still there")
	}
	if code := runCompose([]string{"trim", "--keep", "0"}, &out, &errb); code != 2 {
		t.Fatalf("keep 0: exit %d", code)
	}
	if code := runCompose([]string{"nonsense"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "compose trim") {
		t.Fatalf("usage: %d %q", code, errb.String())
	}
}
