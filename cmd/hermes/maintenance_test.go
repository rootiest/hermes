// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var maintT0 = time.Date(2026, 10, 21, 1, 0, 0, 0, time.UTC)

// maintRig is a temporary home with a fixed clock.
func maintRig(t *testing.T) (home, statePath string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	maintNow = func() time.Time { return maintT0 }
	t.Cleanup(func() { maintNow = time.Now })
	return home, filepath.Join(home, "state.db")
}

func TestMaintenanceOnStatusActiveOff(t *testing.T) {
	home, st := maintRig(t)

	if code, out, _ := hermes(t, []string{"maintenance", "status", "--state", st}); code != 0 || strings.TrimSpace(out) != "maintenance: off" {
		t.Fatalf("before: %d %q", code, out)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Fatalf("active with no window: %d", code)
	}

	code, out, errs := hermes(t, []string{"maintenance", "on", "30m", "docker", "restart"})
	if code != 0 || out != "maintenance on until 01:30 UTC (30m0s): docker restart\n" {
		t.Fatalf("on: %d %q %q", code, out, errs)
	}
	b, _ := os.ReadFile(filepath.Join(home, ".config", "hermes", "maintenance"))
	if string(b) != "1792546200 1792544400 docker restart\n" {
		t.Fatalf("file %q: the format is what bash monitors read", b)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 0 {
		t.Fatalf("active in a window: %d", code)
	}

	maintNow = func() time.Time { return maintT0.Add(10 * time.Minute) }
	code, out, _ = hermes(t, []string{"maintenance", "status", "--state", st})
	if code != 0 || !strings.Contains(out, "on until 01:30 UTC (20m0s left), since 01:00 UTC: docker restart") || !strings.Contains(out, "held so far: 0") {
		t.Fatalf("status: %d %q", code, out)
	}
	code, out, _ = hermes(t, []string{"maintenance", "status", "--json", "--state", st})
	var js struct {
		Active bool   `json:"active"`
		Reason string `json:"reason"`
		File   string `json:"file"`
		Held   int    `json:"held"`
	}
	if err := json.Unmarshal([]byte(out), &js); err != nil || !js.Active || js.Reason != "docker restart" || !strings.HasSuffix(js.File, ".config/hermes/maintenance") {
		t.Fatalf("json: %v %q", err, out)
	}

	code, out, _ = hermes(t, []string{"maintenance", "off", "--state", st})
	if code != 0 || !strings.Contains(out, "maintenance off (it was open for 10m0s)") || !strings.Contains(out, "held: 0") {
		t.Fatalf("off: %d %q", code, out)
	}
	if code, out, _ := hermes(t, []string{"maintenance", "off"}); code != 0 || !strings.Contains(out, "was not on") {
		t.Fatalf("off twice: %d %q", code, out)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Fatalf("active after off: %d", code)
	}
}

func TestMaintenanceOnRefusesWhatItCannotMean(t *testing.T) {
	maintRig(t)
	for name, args := range map[string][]string{
		"no duration": {"maintenance", "on"},
		"seconds":     {"maintenance", "on", "30s"},
		"too long":    {"maintenance", "on", "25h"},
		"not a time":  {"maintenance", "on", "soon"},
		"no command":  {"maintenance"},
		"unknown":     {"maintenance", "pause"},
	} {
		if code, _, _ := hermes(t, args); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Error("a refused on must not open a window")
	}
}

func TestMaintenanceOnAgainExtends(t *testing.T) {
	_, st := maintRig(t)
	hermes(t, []string{"maintenance", "on", "30m", "first"})
	db, err := state.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordNotify(context.Background(), state.NotifyMessage{Created: maintT0.Add(5 * time.Minute), Source: "s", Severity: "warn", Route: "r", Title: "held before extend", Body: "b", Status: state.NotifyHeld}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	maintNow = func() time.Time { return maintT0.Add(20 * time.Minute) }
	code, out, _ := hermes(t, []string{"maintenance", "on", "2h"})
	if code != 0 || !strings.Contains(out, "extended (it was open until 01:30 UTC)") || !strings.Contains(out, "until 03:20 UTC (2h0m0s): first") {
		t.Fatalf("extend without reason: %d %q", code, out)
	}
	code, out, _ = hermes(t, []string{"maintenance", "off", "--state", st})
	if code != 0 || !strings.Contains(out, "held: 1") || !strings.Contains(out, "held before extend") {
		t.Fatalf("off after extend: %d %q", code, out)
	}
}

func TestMaintenanceOffSaysWhatWasHeld(t *testing.T) {
	_, st := maintRig(t)
	hermes(t, []string{"maintenance", "on", "1h", "restart"})
	db, err := state.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	rec := func(at time.Duration, sev, src, title, status string) {
		if _, err := db.RecordNotify(context.Background(), state.NotifyMessage{Created: maintT0.Add(at), Source: src, Severity: sev, Route: "r", Title: title, Body: "b", Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	rec(-time.Minute, "warn", "livesync", "before the window", state.NotifyHeld) // held by an earlier window: not this one's
	rec(time.Minute, "warn", "livesync", "LiveSync problem on Atlas", state.NotifyHeld)
	rec(2*time.Minute, "warn", "livesync", "LiveSync problem on Atlas", state.NotifyHeld)
	rec(3*time.Minute, "notice", "digest", "icons", state.NotifyHeld)
	rec(4*time.Minute, "critical", "disk", "disk full", state.NotifyDelivered) // went through
	db.Close()

	maintNow = func() time.Time { return maintT0.Add(30 * time.Minute) }
	code, out, _ := hermes(t, []string{"maintenance", "status", "--state", st})
	if code != 0 || !strings.Contains(out, "held so far: 3") {
		t.Fatalf("status: %q", out)
	}
	code, out, _ = hermes(t, []string{"maintenance", "off", "--state", st})
	if code != 0 || !strings.Contains(out, "held: 3") || !strings.Contains(out, "  warn livesync: LiveSync problem on Atlas x2") ||
		!strings.Contains(out, "  notice digest: icons") || strings.Contains(out, "before the window") || strings.Contains(out, "disk full") {
		t.Fatalf("off: %q", out)
	}
}

func TestMaintenanceExpiredFileIsOff(t *testing.T) {
	_, st := maintRig(t)
	hermes(t, []string{"maintenance", "on", "30m", "x"})
	maintNow = func() time.Time { return maintT0.Add(time.Hour) }
	code, out, _ := hermes(t, []string{"maintenance", "status", "--state", st})
	if code != 0 || !strings.Contains(out, "maintenance: off (the window ended at 01:30 UTC: x)") {
		t.Fatalf("%d %q", code, out)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Fatal("an expired window is not active")
	}
}

func TestNotifyIsHeldInAWindowAndCriticalIsNot(t *testing.T) {
	r := newNotifyRig(t)
	if code, _, errs := hermes(t, []string{"maintenance", "on", "1h", "planned"}); code != 0 {
		t.Fatalf("on: %d %q", code, errs)
	}

	code, out, errs := r.run("", "--severity", "warn", "something broke")
	if code != 0 || !strings.Contains(out, "held") || !strings.Contains(out, "maintenance until") || !strings.Contains(out, "planned") {
		t.Fatalf("warn: %d %q %q", code, out, errs)
	}
	if n := len(r.got); n != 0 {
		t.Fatalf("a held message reached ntfy (%d requests)", n)
	}

	code, out, errs = r.run("", "--severity", "critical", "disk full")
	if code != 0 || !strings.Contains(out, "delivered") || len(r.got) != 1 {
		t.Fatalf("critical: %d %q %q (%d requests)", code, out, errs, len(r.got))
	}

	hermes(t, []string{"maintenance", "off", "--state", r.state})
	code, out, _ = r.run("", "--severity", "warn", "again")
	if code != 0 || !strings.Contains(out, "delivered") || len(r.got) != 2 {
		t.Fatalf("after off: %d %q (%d requests)", code, out, len(r.got))
	}
}
