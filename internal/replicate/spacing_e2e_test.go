// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"fmt"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// timeline is a home that snapshots every 10 minutes and a standby that asks it every 30 s, on one clock the test moves.
type timeline struct {
	*world
	now  time.Time
	gen  string
	ages []time.Duration // how old each generation was when it was installed
}

func newTimeline(t *testing.T) *timeline {
	t.Helper()
	w, _ := installWorld(t)
	l := &timeline{world: w, now: time.Date(2026, 12, 25, 2, 18, 35, 0, time.UTC)}
	w.owner.Now = func() time.Time { return l.now }
	w.fb.Now = func() time.Time { return l.now }
	w.owner.Services[0].Stamp, w.owner.Services[0].Every = "", 10*time.Minute
	w.fb.Services[0].InstalledStamp, w.fb.Services[0].Every = "", 10*time.Minute
	return l
}

func (l *timeline) installs() int {
	n := 0
	for _, r := range l.runs() {
		if r.Verdict == state.VerdictInstalled {
			n++
		}
	}
	return n
}

// poll is one round of the standby asking, 30 s after the last; the home's data changes all the time.
func (l *timeline) poll(after time.Duration) {
	l.t.Helper()
	l.now = l.now.Add(after)
	exec(l.t, l.live, fmt.Sprintf(`INSERT INTO sessions VALUES (%d, 'x')`, l.now.Unix()))
	l.owner.Tick(bg)
	before := l.installs()
	l.fb.Tick(bg)
	if l.installs() > before {
		l.ages = append(l.ages, l.now.Sub(l.owner.Current("svc").TakenAt))
	}
}

func (l *timeline) run(d time.Duration) {
	l.t.Helper()
	for end := l.now.Add(d); l.now.Before(end); {
		l.poll(30 * time.Second)
	}
}

// restartHome is the home's Hermes starting again: it forgets its generations and takes a new one at once.
func (l *timeline) restartHome() {
	l.t.Helper()
	if err := l.owner.Start(); err != nil {
		l.t.Fatal(err)
	}
}

func TestAStandbyIsBackInStepOneGenerationAfterALateRun(t *testing.T) {
	l := newTimeline(t)
	l.poll(0) // in step: the generation is installed as soon as it is there
	l.poll(2 * time.Minute)
	l.run(10 * time.Minute)
	if len(l.ages) != 2 {
		t.Fatalf("two generations in the first 12 minutes: %v", l.ages)
	}
	l.restartHome() // 2 minutes after a run: a new generation, which the schedule holds back
	l.ages = nil
	l.run(41 * time.Minute)
	if len(l.ages) < 4 {
		t.Fatalf("the late one, then one per generation: %v", l.ages)
	}
	if l.ages[0] > 9*time.Minute {
		t.Errorf("the late one waits no longer than the spacing: %v", l.ages)
	}
	for _, a := range l.ages[1:] {
		if a > time.Minute {
			t.Errorf("every generation after the late one is installed as soon as it is there: %v", l.ages)
		}
	}
}

func TestAHomeThatRestartsOverAndOverIsNotFetchedEveryTime(t *testing.T) {
	l := newTimeline(t)
	l.poll(0)
	for i := 0; i < 60; i++ { // a new generation every 30 s for half an hour
		l.restartHome()
		l.poll(30 * time.Second)
	}
	if n := len(l.ages); n != 4 { // the first, then one every 9 minutes
		t.Errorf("%d installs in half an hour of a 10-minute schedule: %v", n, l.ages)
	}
}
