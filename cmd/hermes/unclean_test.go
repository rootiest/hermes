// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// aliveRig is a host whose Hermes starts, ticks and stops by hand, on a clock and boot id the test sets.
type aliveRig struct {
	t      *testing.T
	home   string
	reboot func(id string)
	now    time.Time
	booted time.Time
	bootNo error
	told   []string
}

func newAliveRig(t *testing.T) *aliveRig {
	home, _ := maintRig(t)
	return &aliveRig{t: t, home: home, reboot: bootRig(t), now: maintT0, booted: maintT0.Add(-time.Hour)}
}

func (r *aliveRig) path() string { return filepath.Join(r.home, "data", "alive.json") }

func (r *aliveRig) start() *aliveWatch {
	r.t.Helper()
	w := &aliveWatch{path: r.path(), window: defaultMaintenancePath(), host: "Atlas", every: time.Minute, settle: time.Minute, clockWait: 10 * time.Minute,
		now: func() time.Time { return r.now }, booted: func() (time.Time, error) { return r.booted, r.bootNo },
		send: func(title, body string) { r.told = append(r.told, title+" | "+body) }}
	if !w.begin() {
		r.t.Fatal("the watch did not begin")
	}
	return w
}

// beats lets n minutes go by.
func (r *aliveRig) beats(w *aliveWatch, n int) {
	for range n {
		r.now = r.now.Add(time.Minute)
		w.tick()
	}
}

// back is the host up again after down, on another boot, with Hermes starting half a minute later.
func (r *aliveRig) back(id string, down time.Duration) {
	r.booted = r.now.Add(down)
	r.now = r.booted.Add(30 * time.Second)
	r.reboot(id)
}

func (r *aliveRig) quiet(why string) {
	r.t.Helper()
	if len(r.told) != 0 {
		r.t.Errorf("%s: %q", why, r.told)
	}
}

func TestAnUncleanStopIsToldOnce(t *testing.T) {
	r := newAliveRig(t)
	w := r.start()
	r.beats(w, 5)
	r.quiet("a first install")
	// the power goes 40 seconds after the last beat, for 3 minutes
	r.now = r.now.Add(40 * time.Second)
	r.back("boot-2", 3*time.Minute)
	w = r.start()
	r.quiet("nothing before the host has settled")
	r.beats(w, 10)
	want := "Atlas restarted without a clean shutdown | Atlas stopped without shutting down: a power cut, a crash or a reset. " +
		"Last known alive 2026-10-21 01:05 UTC, started again 2026-10-21 01:08 UTC."
	if len(r.told) != 1 || r.told[0] != want {
		t.Fatalf("told %q\nwant %q", r.told, want)
	}
	// Hermes restarted, or killed, on the same boot says nothing more
	r.beats(r.start(), 3)
	w = r.start()
	r.beats(w, 3)
	w.end()
	r.beats(r.start(), 3)
	if len(r.told) != 1 {
		t.Errorf("told again: %q", r.told)
	}
}

func TestACleanRebootIsNotTold(t *testing.T) {
	r := newAliveRig(t)
	w := r.start()
	r.beats(w, 5)
	w.end()
	if _, err := os.Stat(r.path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a stopped Hermes leaves the file: %v", err)
	}
	r.back("boot-2", time.Minute)
	r.beats(r.start(), 5)
	r.quiet("a clean reboot")
}

func TestAnUncleanStopInAMaintenanceWindowIsNotTold(t *testing.T) {
	for name, c := range map[string]struct {
		opened, down time.Duration // the window's start after the last beat, and how long the host was away
		reason       string
		quiet        bool
	}{
		"in the window":                          {-10 * time.Minute, time.Minute, "kernel", true},
		"back after the window ended":            {-10 * time.Minute, 2 * time.Hour, "kernel", true},
		"opened between the last beat and that":  {30 * time.Second, time.Minute, "kernel", true},
		"after a window that had already closed": {-3 * time.Hour, time.Minute, "kernel", false},
		"a person's window for an update":        {-10 * time.Minute, time.Minute, "updating the kernel", true},
		"Hermes's own, updating services":        {-10 * time.Minute, time.Minute, updateWindowReason("atlas"), false},
		"Hermes's own, updating a pair":          {-10 * time.Minute, time.Minute, "updating ntfy on atlas and heracles together", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newAliveRig(t)
			r.beats(r.start(), 1)
			at := r.now.Add(c.opened)
			maintNow = func() time.Time { return at }
			if code, _, errs := hermes(t, []string{"maintenance", "on", "30m", c.reason}); code != 0 {
				t.Fatal(errs)
			}
			r.back("boot-2", c.down)
			w := r.start()
			r.beats(w, 5)
			if (len(r.told) == 0) != c.quiet {
				t.Errorf("told %q, want quiet %v", r.told, c.quiet)
			}
			if w.end(); c.quiet {
				r.beats(r.start(), 5)
				r.quiet("nor later")
			}
		})
	}
}

// A stop that was not told yet (Hermes restarted, or the host stopped again, in the first minute) is told by the next start, from the first time alive.
func TestAnUncleanStopNotYetToldIsKept(t *testing.T) {
	r := newAliveRig(t)
	r.beats(r.start(), 5)
	r.back("boot-2", time.Minute)
	r.start().end() // a clean stop before it was told
	r.start()       // and one that was not
	r.back("boot-3", time.Minute)
	r.beats(r.start(), 5)
	if len(r.told) != 1 || !strings.Contains(r.told[0], "Last known alive 2026-10-21 01:05 UTC") {
		t.Errorf("%q", r.told)
	}
}

// A disk that takes no writes cannot remember that the stop was told: it is told once the disk does, and never again and again.
func TestAnUncleanStopOnADiskThatTakesNoWrites(t *testing.T) {
	r := newAliveRig(t)
	r.beats(r.start(), 5)
	r.back("boot-2", time.Minute)
	// a directory where the new file is written first: root, which CI may run as, is refused too
	if err := os.Mkdir(r.path()+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.path()+".tmp", "x"), nil, 0o644)
	w := r.start()
	r.beats(w, 5)
	w = r.start()
	r.beats(w, 5)
	r.quiet("told while it cannot be remembered")
	os.RemoveAll(r.path() + ".tmp")
	r.beats(w, 5)
	if len(r.told) != 1 {
		t.Errorf("told once the disk takes writes: %q", r.told)
	}
}

// A host with no clock of its own starts at an old time until the network gives it the right one.
func TestAnUncleanStopWaitsForTheClock(t *testing.T) {
	r := newAliveRig(t)
	r.beats(r.start(), 5)
	alive := r.now
	r.back("boot-2", -2*time.Hour)
	w := r.start()
	r.beats(w, 4)
	r.quiet("the clock is behind the last known time alive")
	r.booted = alive.Add(2 * time.Minute)
	r.beats(w, 1)
	if len(r.told) != 1 || !strings.Contains(r.told[0], "started again 2026-10-21 01:07 UTC") {
		t.Errorf("%q", r.told)
	}
	// a clock that stays behind, or a start time that cannot be read: told without it
	for name, set := range map[string]func(){"behind": func() {}, "unreadable": func() { r.bootNo = errors.New("no btime") }} {
		r.told = nil
		w.end()
		r.start()
		r.back("boot-"+name, -2*time.Hour)
		set()
		r.beats(r.start(), 15)
		if len(r.told) != 1 || strings.Contains(r.told[0], "started again") || !strings.HasSuffix(r.told[0], "UTC.") {
			t.Errorf("%s: %q", name, r.told)
		}
	}
}

func TestADamagedAliveFileIsWrittenAnew(t *testing.T) {
	r := newAliveRig(t)
	os.MkdirAll(filepath.Dir(r.path()), 0o755)
	for _, s := range []string{"", "{", `{"boot_id":"boot-0"}`} {
		os.WriteFile(r.path(), []byte(s), 0o644)
		r.beats(r.start(), 3)
		if b, _ := os.ReadFile(r.path()); !strings.Contains(string(b), `"boot_id":"boot-1"`) {
			t.Errorf("%q became %q", s, b)
		}
	}
	r.quiet("a file that says nothing")
}

// The whole path: a daemon that was cut off, its next start on another boot, the message at the notifier, and a stop that leaves no file.
func TestRunDaemonTellsOfAnUncleanStop(t *testing.T) {
	n := newNotifyRig(t)
	bootRig(t)
	oldEvery, oldSettle := aliveEvery, aliveSettle
	aliveEvery, aliveSettle = 20*time.Millisecond, 0
	t.Cleanup(func() { aliveEvery, aliveSettle = oldEvery, oldSettle })
	path := filepath.Join(n.home, ".local", "share", "hermes", "alive.json")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{"boot_id":"boot-0","alive":"2020-01-02T03:04:05Z"}`), 0o644)
	// a window opened since is about other work, and does not hold the message
	if code, _, errs := hermes(t, []string{"maintenance", "on", "30m", "kernel"}); code != 0 {
		t.Fatal(errs)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() {
		done <- runDaemon(ctx, runOptions{manifest: n.manifest, host: "h1", docker: filepath.Join(n.home, "none.sock"), listen: "127.0.0.1:0", interval: time.Hour}, ready)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not start listening")
	}
	find := func() (told int) {
		n.mu.Lock()
		defer n.mu.Unlock()
		for i, h := range n.got {
			if h.Get("Title") == "h1 restarted without a clean shutdown" && strings.Contains(n.bodies[i], "Last known alive 2020-01-02 03:04 UTC, started again 20") {
				told++
			}
		}
		return told
	}
	for end := time.Now().Add(10 * time.Second); find() == 0 && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"boot_id":"boot-1"`) {
		t.Errorf("the file while Hermes runs: %q", b)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("daemon did not stop")
	}
	if got := find(); got != 1 {
		t.Errorf("told %d times, want once", got)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stopped daemon leaves the file: %v", err)
	}
}
