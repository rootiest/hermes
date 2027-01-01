// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// plannedRig is a planWatch on the clock of the commands, and how to set that clock.
func plannedRig(t *testing.T, st string) (*planWatch, func(time.Duration)) {
	t.Helper()
	w := &planWatch{path: defaultMaintenancePath(), statePath: st, now: func() time.Time { return maintNow() }}
	return w, func(d time.Duration) { maintNow = func() time.Time { return maintT0.Add(d) } }
}

func holdMessage(t *testing.T, st, title string, at time.Duration) {
	t.Helper()
	db, err := state.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.RecordNotify(context.Background(), state.NotifyMessage{Created: maintT0.Add(at), Source: "s", Severity: "warn", Route: "r", Title: title, Body: "b", Status: state.NotifyHeld}); err != nil {
		t.Fatal(err)
	}
}

func windowNow() maintenance.State {
	st, _ := maintenance.Read(defaultMaintenancePath(), maintNow())
	return st
}

func TestAPlannedWindowOpensAndEndsAtItsTimes(t *testing.T) {
	f, st := noticeRig(t)
	reboot := bootRig(t)
	w, at := plannedRig(t, st)
	code, out, errs := hermes(t, []string{"maintenance", "on", "2h", "--from", "2026-10-21 03:00", "--notice", "Atlas will restart", "--to", "public", "--until-reboot", "provider", "work"})
	if code != 0 || out != "planned #1 from 2026-10-21 03:00 UTC for 2h0m0s: provider work; notice for public: Atlas will restart; closes itself after a reboot\n" {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	w.tick()
	if windowNow().Active || len(f.posted) != 0 {
		t.Fatal("it opened, or told the page, ahead of its time")
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Error("active before it starts")
	}
	if _, out, _ := hermes(t, []string{"maintenance", "status", "--state", st}); !strings.Contains(out, "maintenance: off\n") || !strings.Contains(out, "planned: #1 from 2026-10-21 03:00 UTC") {
		t.Errorf("status: %q", out)
	}
	var js struct {
		Active  bool               `json:"active"`
		Planned []maintenance.Plan `json:"planned"`
	}
	_, out, _ = hermes(t, []string{"maintenance", "status", "--json", "--state", st})
	if err := json.Unmarshal([]byte(out), &js); err != nil || js.Active || len(js.Planned) != 1 || js.Planned[0].Reason != "provider work" {
		t.Errorf("json: %v %q", err, out)
	}

	reboot("boot-2") // a reboot before it opens is not the one it waits for
	at(2*time.Hour + 10*time.Second)
	w.tick()
	end := maintT0.Add(4 * time.Hour)
	if got := windowNow(); !got.Active || !got.Until.Equal(end) || got.Reason != "provider work" {
		t.Fatalf("opened: %+v", got)
	}
	if len(f.posted) != 1 || !f.posted[0].Until.Equal(end) || f.posted[0].Text != "Atlas will restart" {
		t.Errorf("the notice: %+v", f.posted)
	}
	if r, _ := maintenance.ReadReboot(defaultMaintenancePath()); r == nil || r.BootID != "boot-2" {
		t.Errorf("the reboot record: %+v", r)
	}
	w.tick()
	if len(f.posted) != 1 {
		t.Error("opened twice")
	}
	holdMessage(t, st, "in it", 3*time.Hour)
	holdMessage(t, st, "in it", 3*time.Hour+time.Minute)
	holdMessage(t, st, "in a later one", 5*time.Hour)

	at(6 * time.Hour)
	w.tick()
	w.tick()
	_, out, _ = hermes(t, []string{"maintenance", "history"})
	if out != "2026-10-21 03:00 UTC  for 1h59m50s, its time was up, held 2: provider work\n  warn s: in it x2\n" {
		t.Errorf("history: %q", out)
	}
	if _, out, _ := hermes(t, []string{"maintenance", "status", "--state", st}); !strings.Contains(out, "the window ended at 05:00 UTC") {
		t.Errorf("status still tells of the ended window: %q", out)
	}
}

func TestPlannedWindowsThatAreRefusedOrCancelled(t *testing.T) {
	maintRig(t)
	for name, args := range map[string][]string{
		"in the past":        {"maintenance", "on", "1h", "--from", "2026-10-21 00:30"},
		"not a time":         {"maintenance", "on", "1h", "--from", "later"},
		"empty":              {"maintenance", "on", "1h", "--from", ""},
		"from on done":       {"maintenance", "done", "--from", "22:00"},
		"cancel nothing":     {"maintenance", "cancel"},
		"cancel a word":      {"maintenance", "cancel", "all"},
		"a negative history": {"maintenance", "history", "-n", "-1"},
	} {
		if code, _, _ := hermes(t, args); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	if code, out, _ := hermes(t, []string{"maintenance", "on", "1h", "--from", "22:00"}); code != 0 || !strings.Contains(out, "#1 from 2026-10-21 22:00 UTC for 1h0m0s: planned maintenance") {
		t.Fatalf("%d %q", code, out)
	}
	if code, _, errs := hermes(t, []string{"maintenance", "on", "1h", "--from", "22:30"}); code != 1 || !strings.Contains(errs, "overlaps planned window #1") {
		t.Errorf("overlapping: %d %q", code, errs)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "cancel", "7"}); code != 1 {
		t.Error("cancelled a window that is not planned")
	}
	if code, out, _ := hermes(t, []string{"maintenance", "cancel", "#1"}); code != 0 || !strings.HasPrefix(out, "cancelled #1 from ") {
		t.Errorf("cancel: %d %q", code, out)
	}
	if _, out, _ := hermes(t, []string{"maintenance", "status"}); strings.Contains(out, "planned") {
		t.Errorf("still there: %q", out)
	}
}

func TestAPlannedWindowWhenHermesWasOff(t *testing.T) {
	_, st := maintRig(t)
	w, at := plannedRig(t, st)
	hermes(t, []string{"maintenance", "on", "1h", "--from", "02:00", "missed"})
	hermes(t, []string{"maintenance", "on", "1h", "--from", "04:00", "late"})
	at(3*time.Hour + 40*time.Minute) // 04:40: the first is over, the second has 20 minutes left
	w.tick()
	if got := windowNow(); !got.Active || got.Reason != "late" || !got.Until.Equal(maintT0.Add(4*time.Hour)) {
		t.Errorf("the late one: %+v", got)
	}
	if _, out, _ := hermes(t, []string{"maintenance", "history"}); out != "2026-10-21 02:00 UTC  planned but never opened: Hermes was not running: missed\n" {
		t.Errorf("the missed one: %q", out)
	}
}

func TestAPlannedWindowTakesOverAnOpenOne(t *testing.T) {
	_, st := maintRig(t)
	w, at := plannedRig(t, st)
	hermes(t, []string{"maintenance", "on", "1h", "--from", "02:00", "planned work"})

	// an update run's window ends with the run, but not once the planned one has begun
	up := &updateWindow{path: defaultMaintenancePath(), reason: updateWindowReason("atlas"), now: func() time.Time { return maintNow() }}
	at(50 * time.Minute)
	up.cover(3 * time.Hour)
	at(time.Hour)
	w.tick()
	up.cover(6 * time.Hour)
	up.close()
	if got := windowNow(); !got.Active || got.Reason != "planned work" || !got.Until.Equal(maintT0.Add(50*time.Minute+3*time.Hour)) {
		t.Errorf("the later end and the planned reason: %+v", got)
	}
}

func TestMaintenanceHistory(t *testing.T) {
	_, st := maintRig(t)
	_, at := plannedRig(t, st)
	if code, out, _ := hermes(t, []string{"maintenance", "history"}); code != 0 || out != "no maintenance window has ended yet\n" {
		t.Errorf("empty: %d %q", code, out)
	}
	if _, out, _ := hermes(t, []string{"maintenance", "history", "--json"}); strings.TrimSpace(out) != "[]" {
		t.Errorf("empty json: %q", out)
	}
	hermes(t, []string{"maintenance", "on", "30m", "first"})
	at(10 * time.Minute)
	hermes(t, []string{"maintenance", "done", "--state", st})
	hermes(t, []string{"maintenance", "done", "--state", st}) // there is none: nothing to keep
	at(time.Hour)
	hermes(t, []string{"maintenance", "on", "30m", "second"})
	at(2 * time.Hour) // the second ran out with no daemon to see it, and a new one replaces it
	hermes(t, []string{"maintenance", "on", "30m", "third", "--state", st})
	if _, out, _ := hermes(t, []string{"maintenance", "history"}); out != "2026-10-21 02:00 UTC  for 30m0s, its time was up, held 0: second\n2026-10-21 01:00 UTC  for 10m0s, closed by hand, held 0: first\n" {
		t.Errorf("history: %q", out)
	}
	if _, out, _ := hermes(t, []string{"maintenance", "history", "-n", "1"}); strings.Contains(out, "first") {
		t.Errorf("-n 1: %q", out)
	}
}

func TestUpdateWindowsAreNotKept(t *testing.T) {
	_, st := maintRig(t)
	w, at := plannedRig(t, st)
	up := &updateWindow{path: defaultMaintenancePath(), reason: updateWindowReason("atlas"), now: func() time.Time { return maintNow() }}
	up.cover(30 * time.Minute)
	at(time.Hour)
	w.tick()
	if got, _ := maintenance.History(defaultMaintenancePath()); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

func TestAnUnreadablePlanOpensNothing(t *testing.T) {
	_, st := maintRig(t)
	w, at := plannedRig(t, st)
	hermes(t, []string{"maintenance", "on", "1h", "--from", "02:00"})
	os.WriteFile(maintenance.PlansPath(defaultMaintenancePath()), []byte("{"), 0o600)
	at(time.Hour)
	w.tick()
	if windowNow().Active {
		t.Error("opened")
	}
	if code, _, errs := hermes(t, []string{"maintenance", "status"}); code != 0 || !strings.Contains(errs, "planned windows cannot be read") {
		t.Errorf("status: %d %q", code, errs)
	}
}
