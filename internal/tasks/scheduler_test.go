// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// clock is a fake clock: After advances it instead of waiting, so a scheduler test runs instantly.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var t0 = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC) // a Friday

func sched(t *testing.T, s string) Config {
	t.Helper()
	p, err := schedule.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return Config{Mode: manifest.ModeOn, Schedule: p, Timeout: time.Second, MaxObjects: 5, MaxBytes: 1000}
}

func TestInitialDue(t *testing.T) {
	every := Entry{&fake{name: "e"}, sched(t, "every 1h")}
	cal := Entry{&fake{name: "c"}, sched(t, "sun 04:13")}
	g := newRig(t, every, cal)
	s := &Scheduler{R: g.r}

	if got := s.initialDue(bg, every, t0); !got.Equal(t0.Add(StartDelay)) {
		t.Errorf("an interval task that never ran starts shortly after start, not at once: %v", got)
	}
	if got := s.initialDue(bg, cal, t0); !got.Equal(time.Date(2026, 10, 18, 4, 13, 0, 0, time.UTC)) {
		t.Errorf("a calendar task waits for its slot: %v", got)
	}
	// It counts from the last recorded run: 20 minutes ago, so 40 more minutes.
	g.db.RecordRun(bg, state.Run{Task: "e", Mode: "on", Started: t0.Add(-21 * time.Minute), Finished: t0.Add(-20 * time.Minute), Status: state.StatusOK})
	if got := s.initialDue(bg, every, t0); !got.Equal(t0.Add(40 * time.Minute)) {
		t.Errorf("anchored on the last run: %v", got)
	}
	// Overdue after a long downtime: not instantly, but after the start delay.
	g.db.RecordRun(bg, state.Run{Task: "e", Mode: "on", Started: t0.Add(-9 * time.Hour), Finished: t0.Add(-9 * time.Hour), Status: state.StatusOK}) // older: Last is still the 20 minutes ago one
	g2 := newRig(t, every)
	g2.db.RecordRun(bg, state.Run{Task: "e", Mode: "on", Started: t0.Add(-9 * time.Hour), Finished: t0.Add(-9 * time.Hour), Status: state.StatusOK})
	if got := (&Scheduler{R: g2.r}).initialDue(bg, every, t0); !got.Equal(t0.Add(StartDelay)) {
		t.Errorf("overdue: %v", got)
	}
}

func TestSchedulerRunsTasksInDueOrderOneAtATime(t *testing.T) {
	var order []string
	var running, overlapped int32
	var mu sync.Mutex
	rec := func(name string) func(context.Context) (Plan, error) {
		return func(context.Context) (Plan, error) {
			mu.Lock()
			running++
			if running > 1 {
				overlapped++
			}
			order = append(order, name)
			running--
			mu.Unlock()
			return Plan{}, nil
		}
	}
	a := &fake{name: "a", plan: rec("a")}
	b := &fake{name: "b", plan: rec("b")}
	off := &fake{name: "off", plan: rec("off")}
	c := &clock{t: t0}
	offCfg := sched(t, "every 1m")
	offCfg.Mode = manifest.ModeOff
	g := newRig(t, Entry{a, sched(t, "every 1h")}, Entry{b, sched(t, "every 30m")}, Entry{off, offCfg})
	g.r.Now = c.now
	ctx, cancel := context.WithCancel(bg)
	runs := 0
	g.r.Logf = func(f string, a ...any) {
		if strings.HasPrefix(f, "task %s") {
			if runs++; runs == 5 {
				cancel()
			}
		}
	}
	s := &Scheduler{R: g.r, After: func(d time.Duration) <-chan time.Time {
		c.add(d)
		ch := make(chan time.Time, 1)
		ch <- c.now()
		return ch
	}}
	s.Run(ctx)

	// a is due at +1m then hourly, b at +1m then every 30 minutes: a@1m b@1m b@31m a@61m b@61m (ties go to the name that sorts first).
	if got := strings.Join(order, ","); got != "a,b,b,a,b" {
		t.Errorf("order: %s", got)
	}
	if overlapped != 0 {
		t.Error("tasks must run one at a time")
	}
	for _, n := range order {
		if n == "off" {
			t.Error("a task that is off is not scheduled")
		}
	}
}

func TestSchedulerSkipsAMissedCalendarSlot(t *testing.T) {
	cal := &fake{name: "c"}
	g := newRig(t, Entry{cal, sched(t, "daily 03:00")})
	got := (&Scheduler{R: g.r}).initialDue(bg, g.r.Entries[0], t0) // started at 12:00: today's 03:00 slot was missed, the next is tomorrow's
	if !got.Equal(time.Date(2026, 10, 17, 3, 0, 0, 0, time.UTC)) {
		t.Errorf("no catch-up: %v", got)
	}
}

func TestSchedulerRetriesWhenTheLockIsTaken(t *testing.T) {
	f := &fake{name: "t"}
	c := &clock{t: t0}
	g := newRig(t, Entry{f, sched(t, "every 1h")})
	g.r.Now = c.now
	// Something else (a hand-started run) holds the lock.
	lf, err := os.OpenFile(g.r.LockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	g.r.Logf = func(format string, a ...any) {
		if strings.Contains(format, "another run holds the lock") {
			cancel()
		}
	}
	s := &Scheduler{R: g.r, After: func(d time.Duration) <-chan time.Time {
		c.add(d)
		ch := make(chan time.Time, 1)
		ch <- c.now()
		return ch
	}}
	s.Run(ctx)
	// The log line comes before the scheduler sets the retry time, so read it after Run returned.
	s.mu.Lock()
	next := s.next["t"]
	s.mu.Unlock()
	if f.applied.Load() != 0 {
		t.Error("it must not run while the lock is taken")
	}
	if want := c.now().Add(BusyRetry); !next.Equal(want) {
		t.Errorf("retry in a minute: next %v, want %v", next, want)
	}
}

func TestSchedulerKeepsHistoryTo90Days(t *testing.T) {
	c := &clock{t: t0}
	g := newRig(t, Entry{&fake{name: "t"}, sched(t, "every 1h")})
	g.r.Now = c.now
	g.db.RecordRun(bg, state.Run{Task: "t", Mode: "on", Started: t0.Add(-100 * 24 * time.Hour), Finished: t0.Add(-100 * 24 * time.Hour), Status: state.StatusOK})
	g.db.RecordRun(bg, state.Run{Task: "t", Mode: "on", Started: t0.Add(-80 * 24 * time.Hour), Finished: t0.Add(-80 * 24 * time.Hour), Status: state.StatusOK})
	ctx, cancel := context.WithCancel(bg)
	// Housekeeping happens first, at start; the first wait for the task is where the test stops the loop.
	s := &Scheduler{R: g.r, After: func(time.Duration) <-chan time.Time { cancel(); return nil }}
	s.Run(ctx)
	runs, _ := g.db.Runs(bg, "t", 10)
	if len(runs) != 1 || !runs[0].Started.Equal(t0.Add(-80*24*time.Hour)) {
		t.Errorf("only the run older than 90 days goes: %+v", runs)
	}
}

func TestStatus(t *testing.T) {
	c := &clock{t: t0}
	f := &fake{name: "t"}
	g := newRig(t, Entry{f, sched(t, "every 1h")}, Entry{&fake{name: "a"}, func() Config { x := sched(t, "daily 04:00"); x.Mode = manifest.ModeDryRun; return x }()})
	g.r.Now = c.now
	ov, err := g.r.Status(bg, nil)
	if err != nil || len(ov.Tasks) != 2 || ov.Tasks[0].Name != "a" || ov.KillSwitch {
		t.Fatalf("%+v %v", ov, err)
	}
	if ov.Tasks[1].Next != nil || ov.Tasks[1].Last != nil || ov.Tasks[1].Schedule != "every 1h0m0s" || ov.Tasks[1].Effective != "on" {
		t.Errorf("without a scheduler there is no next time: %+v", ov.Tasks[1])
	}
	g.kill(t)
	g.r.Run(bg, "t", RunOptions{})
	s := &Scheduler{R: g.r, next: map[string]time.Time{"t": t0.Add(time.Hour)}, cur: "t"}
	ov, _ = g.r.Status(bg, s)
	tt := ov.Tasks[1]
	if !ov.KillSwitch || tt.Effective != "dry-run" || tt.Mode != "on" || tt.Next == nil || !tt.Next.Equal(t0.Add(time.Hour)) || !tt.Running || tt.Last == nil || tt.Last.Mode != "dry-run" {
		t.Errorf("%+v", tt)
	}
}
