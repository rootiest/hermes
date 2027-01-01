// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
)

// bootRig points the boot id at a file the test writes, and returns how to "reboot".
func bootRig(t *testing.T) func(id string) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "boot_id")
	old := maintenance.BootIDFile
	maintenance.BootIDFile = f
	t.Cleanup(func() { maintenance.BootIDFile = old })
	set := func(id string) { os.WriteFile(f, []byte(id+"\n"), 0o644) }
	set("boot-1")
	return set
}

func TestMaintenanceOnUntilReboot(t *testing.T) {
	f, st := noticeRig(t)
	reboot := bootRig(t)
	code, out, errs := hermes(t, []string{"maintenance", "on", "30m", "--notice", "Atlas is restarting", "--to", "public", "--until-reboot", "--complete", "Atlas is back", "--for", "2h", "kernel"})
	if code != 0 || !strings.Contains(out, "it closes itself once this host has rebooted and its checks pass") || len(f.posted) != 1 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	r, err := maintenance.ReadReboot(defaultMaintenancePath())
	if err != nil || r == nil || r.BootID != "boot-1" || r.Complete != "Atlas is back" || r.For != 2*time.Hour || strings.Join(r.To, ",") != "public" {
		t.Fatalf("the record: %+v %v", r, err)
	}
	if _, out, _ := hermes(t, []string{"maintenance", "status", "--state", st}); !strings.Contains(out, `closes itself once this host has rebooted and its checks pass, then posts "Atlas is back" for 2h0m0s`) {
		t.Errorf("status: %q", out)
	}
	reboot("boot-2")
	if _, out, _ := hermes(t, []string{"maintenance", "status", "--state", st}); !strings.Contains(out, "this host has rebooted: it closes once its checks pass") {
		t.Errorf("status after the reboot: %q", out)
	}
	// extended, it keeps the record; done forgets it
	hermes(t, []string{"maintenance", "on", "1h"})
	if r, _ := maintenance.ReadReboot(defaultMaintenancePath()); r == nil {
		t.Fatal("extending the window dropped --until-reboot")
	}
	hermes(t, []string{"maintenance", "done", "--state", st})
	if r, _ := maintenance.ReadReboot(defaultMaintenancePath()); r != nil {
		t.Errorf("done left the record: %+v", r)
	}
	// a new window without the flag keeps nothing of an old record
	maintenance.WriteReboot(defaultMaintenancePath(), maintenance.Reboot{BootID: "boot-0"})
	hermes(t, []string{"maintenance", "on", "30m"})
	if r, _ := maintenance.ReadReboot(defaultMaintenancePath()); r != nil {
		t.Errorf("a new window kept an old record: %+v", r)
	}
}

func TestMaintenanceUntilRebootRefusals(t *testing.T) {
	f, _ := noticeRig(t)
	bootRig(t)
	for name, args := range map[string][]string{
		"complete with no until-reboot": {"maintenance", "on", "30m", "--complete", "back", "--to", "public"},
		"complete with no audience":     {"maintenance", "on", "30m", "--until-reboot", "--complete", "back"},
		"for over a week":               {"maintenance", "on", "30m", "--until-reboot", "--complete", "back", "--to", "public", "--for", "200h"},
		"for with no complete":          {"maintenance", "on", "30m", "--until-reboot", "--for", "1h"},
		"until-reboot on done":          {"maintenance", "done", "--until-reboot"},
	} {
		if code, _, _ := hermes(t, args); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	maintenance.BootIDFile = filepath.Join(t.TempDir(), "missing")
	if code, _, errs := hermes(t, []string{"maintenance", "on", "30m", "--until-reboot"}); code != 1 || !strings.Contains(errs, "nothing was opened") {
		t.Errorf("no boot id: %d %q", code, errs)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Error("a refused on opened a window")
	}
	if len(f.posted) != 0 {
		t.Errorf("%+v", f.posted)
	}
}

// watchRig opens a window with --until-reboot on boot-1 and returns a watch on a clock that moves 10s at each look, checking every millisecond.
func watchRig(t *testing.T, problems func(context.Context) []string) (*rebootWatch, func(string), *[]maintenance.Reboot) {
	maintRig(t)
	reboot := bootRig(t)
	if code, out, errs := hermes(t, []string{"maintenance", "on", "1h", "--until-reboot", "kernel"}); code != 0 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	var mu sync.Mutex
	now := maintT0
	var finished []maintenance.Reboot
	w := &rebootWatch{path: defaultMaintenancePath(), problems: problems, settle: 2 * time.Minute, every: time.Millisecond,
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			now = now.Add(10 * time.Second)
			return now
		},
		finish: func(r maintenance.Reboot) { finished = append(finished, r) }}
	return w, reboot, &finished
}

func runWatch(t *testing.T, w *rebootWatch) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.run(ctx)
	if ctx.Err() != nil {
		t.Fatal("the watch did not end")
	}
}

func TestRebootWatchDoesNothingOnTheSameBoot(t *testing.T) {
	w, _, finished := watchRig(t, nil)
	runWatch(t, w)
	if len(*finished) != 0 {
		t.Errorf("a daemon restart closed the window: %+v", *finished)
	}
}

func TestRebootWatchClosesOnceHealthy(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	w, reboot, finished := watchRig(t, func(context.Context) []string {
		mu.Lock()
		defer mu.Unlock()
		calls++
		switch calls {
		case 1, 2, 4: // a container still starting, gone, back for one look
			return []string{"container photos not running"}
		}
		return nil
	})
	reboot("boot-2")
	runWatch(t, w)
	if len(*finished) != 1 || (*finished)[0].BootID != "boot-1" {
		t.Fatalf("finished: %+v", *finished)
	}
	if calls != 6 {
		t.Errorf("it closed after %d looks, want two clean in a row after the last problem (6)", calls)
	}
}

func TestRebootWatchWaitsForTheSettleTime(t *testing.T) {
	looked := 0
	w, reboot, finished := watchRig(t, func(context.Context) []string { looked++; return nil })
	reboot("boot-2")
	start := maintT0.Add(10 * time.Second)
	var first time.Time
	inner := w.problems
	w.problems = func(ctx context.Context) []string {
		if first.IsZero() {
			first = w.now()
		}
		return inner(ctx)
	}
	runWatch(t, w)
	if len(*finished) != 1 || first.Sub(start) < 2*time.Minute {
		t.Errorf("looked first %s after the start: %+v", first.Sub(start), *finished)
	}
}

func TestRebootWatchGivesUpWhenTheWindowEnds(t *testing.T) {
	w, reboot, finished := watchRig(t, func(context.Context) []string { return []string{"disk full"} })
	reboot("boot-2")
	runWatch(t, w) // the clock reaches the window's end, an hour on
	if len(*finished) != 0 {
		t.Errorf("an unhealthy host closed its window: %+v", *finished)
	}
	if r, _ := maintenance.ReadReboot(defaultMaintenancePath()); r != nil {
		t.Errorf("the record stayed: %+v", r)
	}
}

func TestRebootWatchStopsWhenDoneByHand(t *testing.T) {
	w, reboot, finished := watchRig(t, func(context.Context) []string {
		hermes(t, []string{"maintenance", "done"})
		return []string{"something"}
	})
	reboot("boot-2")
	runWatch(t, w)
	if len(*finished) != 0 {
		t.Errorf("%+v", *finished)
	}
}

// The real close: the window is closed, its notice withdrawn and the completion posted for the audience and time given to on.
func TestRebootWatchClosesAsDoneDoes(t *testing.T) {
	f, st := noticeRig(t)
	reboot := bootRig(t)
	if code, out, errs := hermes(t, []string{"maintenance", "on", "30m", "--notice", "Restarting", "--to", "vip", "--until-reboot", "--complete", "Back", "--for", "90m"}); code != 0 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	reboot("boot-2")
	w := newRebootWatch("", nil, nil)
	w.statePath, w.settle, w.every = st, 0, time.Millisecond
	w.now = func() time.Time { return maintT0.Add(5 * time.Minute) }
	runWatch(t, w)
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Error("the window is still open")
	}
	if len(f.withdrawn) != 1 || f.withdrawn[0] != f.posted[0].ID || len(f.posted) != 2 {
		t.Fatalf("posted %+v, withdrew %v", f.posted, f.withdrawn)
	}
	c := f.posted[1]
	if c.Text != "Back" || strings.Join(c.To, ",") != "vip" || !c.Until.Equal(maintT0.Add(5*time.Minute+90*time.Minute)) {
		t.Errorf("the completion: %+v", c)
	}
	if r, _ := maintenance.ReadReboot(defaultMaintenancePath()); r != nil {
		t.Errorf("the record stayed: %+v", r)
	}
}

// A component that Home Assistant cannot vouch for yet keeps the window open although /problems is empty, and so does the time the status page needs to
// believe that it is back.
func TestRebootWatchWaitsForTheChecks(t *testing.T) {
	w, reboot, finished := watchRig(t, func(context.Context) []string { return nil })
	w.confirm = 2 * time.Minute
	looks, lastOpen := 0, time.Time{}
	w.checks = openChecks(func() []string {
		looks++
		var lines []string
		switch {
		case looks < 3: // not run yet
		case looks < 20:
			lines = []string{"ma-matter up 1ms 1 node", "ma-devices unknown Home Assistant has just started"}
		case looks == 22: // up for a moment, then not
			lines = []string{"ma-matter down container unhealthy", "ma-devices up 76ms 2 of 24 devices offline"}
		default:
			return []string{"ma-matter up 1ms 1 node", "ma-devices up 76ms 2 of 24 devices offline"}
		}
		lastOpen = w.now()
		return lines
	})
	var closed time.Time
	finish := w.finish
	w.finish = func(r maintenance.Reboot) { closed = w.now(); finish(r) }
	reboot("boot-2")
	runWatch(t, w)
	if len(*finished) != 1 {
		t.Fatalf("finished: %+v", *finished)
	}
	if looks <= 22 || closed.Sub(lastOpen) < 2*time.Minute {
		t.Errorf("closed after %d looks, %s after a check was last not up", looks, closed.Sub(lastOpen))
	}
}

func TestRebootWatchKeepsTheWindowForACheckThatStaysDown(t *testing.T) {
	w, reboot, finished := watchRig(t, func(context.Context) []string { return nil })
	w.checks = openChecks(func() []string { return []string{"ma-zigbee down frontend not answering"} })
	reboot("boot-2")
	runWatch(t, w) // the clock reaches the window's end
	if len(*finished) != 0 {
		t.Errorf("a host with a check down closed its window: %+v", *finished)
	}
}
