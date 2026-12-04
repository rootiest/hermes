// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type fleetRig struct {
	d     *FleetDigest
	g     *rig
	now   time.Time
	down  map[string]bool
	fill  func(h *digest.History)
	since map[string]time.Time
	sent  []string // route | title
	fail  error
}

func newFleetRig(t *testing.T, mode string) *fleetRig {
	t.Helper()
	r := &fleetRig{now: time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC), down: map[string]bool{}, since: map[string]time.Time{}}
	r.d = &FleetDigest{Hosts: []string{"atlas", "heracles"}, Now: func() time.Time { return r.now },
		Fetch: func(_ context.Context, host string, since time.Time) (*digest.History, error) {
			r.since[host] = since
			if r.down[host] {
				return nil, errors.New("timeout")
			}
			h := &digest.History{Host: host, Since: since, Until: r.now}
			if r.fill != nil {
				r.fill(h)
			}
			return h, nil
		},
		Send: func(_ context.Context, route, _, title, _, _ string, _ map[string]string) error {
			if r.fail == nil {
				r.sent = append(r.sent, route+" | "+title)
			}
			return r.fail
		}}
	cfg := sched(t, "mon 10:00 America/New_York")
	cfg.Mode, cfg.MaxObjects = mode, 200
	r.g = newRig(t, Entry{r.d, cfg})
	r.d.State = r.g.db
	return r
}

func (r *fleetRig) run(t *testing.T) *state.Run {
	t.Helper()
	run, err := r.g.r.Run(bg, "digest", RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestACleanWeekIsStillSentAndHasNoPush(t *testing.T) {
	r := newFleetRig(t, manifest.ModeOn)
	if run := r.run(t); run.Status != state.StatusOK || len(r.sent) != 1 || r.sent[0] != "digest | 2026-12-07 (✓) - Hermes Weekly Digest" {
		t.Fatalf("%+v %v", run, r.sent)
	}
	if !r.since["atlas"].Equal(r.now.Add(-digestFirst)) {
		t.Errorf("the first digest covers a week: %s", r.since["atlas"])
	}
}

func TestAnUnreachableHostIsCoveredNextTime(t *testing.T) {
	r := newFleetRig(t, manifest.ModeOn)
	first := r.now
	r.down["atlas"] = true
	r.run(t)
	if len(r.sent) != 2 || !strings.Contains(r.sent[0], "(1⚠)") || !strings.HasPrefix(r.sent[1], "digest-push | ") {
		t.Fatalf("%v", r.sent)
	}
	r.down["atlas"], r.now = false, r.now.Add(7*24*time.Hour)
	r.run(t)
	if !r.since["heracles"].Equal(first) || !r.since["atlas"].Before(first.Add(time.Second)) || !r.since["atlas"].Equal(first.Add(-digestFirst)) {
		t.Errorf("atlas's missed week is in the next digest: atlas from %s, heracles from %s", r.since["atlas"], r.since["heracles"])
	}
}

func TestADigestNotSentMovesNothing(t *testing.T) {
	r := newFleetRig(t, manifest.ModeOn)
	r.fail = errors.New("every channel is down")
	if run := r.run(t); run.Status != state.StatusFailed || !r.d.LastDone(bg).IsZero() {
		t.Errorf("%+v, delivered %s", run, r.d.LastDone(bg))
	}
	dry := newFleetRig(t, manifest.ModeDryRun)
	if dry.run(t); len(dry.sent) != 0 || !dry.d.LastDone(bg).IsZero() {
		t.Errorf("a dry run sends and moves nothing: %v", dry.sent)
	}
}

func TestAVeryBadWeekIsNotRefused(t *testing.T) {
	r := newFleetRig(t, manifest.ModeOn)
	r.fill = func(h *digest.History) {
		for i := 0; i < 400; i++ {
			h.Problems = append(h.Problems, fmt.Sprintf("problem %d", i))
		}
	}
	if run := r.run(t); run.Status != state.StatusOK || len(r.sent) != 2 {
		t.Errorf("%s %s %v", run.Status, run.Error, r.sent)
	}
}

func TestAMissedMondayIsCaughtUp(t *testing.T) {
	r := newFleetRig(t, manifest.ModeOn)
	s := &Scheduler{R: r.g.r}
	e := r.g.r.Entries[0]
	next := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	if got := s.initialDue(bg, e, next.Add(20*time.Minute)); !got.Equal(next.AddDate(0, 0, 7)) {
		t.Errorf("never delivered: waits for its slot, got %s", got)
	}
	r.run(t) // delivered Monday the 7th
	if got := s.initialDue(bg, e, next.Add(-time.Hour)); !got.Equal(next) {
		t.Errorf("nothing missed yet: %s", got)
	}
	if late := next.Add(20 * time.Minute); !s.initialDue(bg, e, late).Equal(late.Add(StartDelay)) {
		t.Errorf("missed by 20 minutes: %s", s.initialDue(bg, e, late))
	}
}

func TestADigestOnDemandLeavesTheWeeklyOneAlone(t *testing.T) {
	r := newFleetRig(t, manifest.ModeOn)
	r.run(t)
	weekly := r.now
	r.sent, r.now = nil, r.now.Add(48*time.Hour)
	r.fill = func(h *digest.History) { h.Problems = []string{"disk low"} }
	r.d.OnDemand = true
	if run, err := r.g.r.Run(bg, "digest", RunOptions{Manual: true, Apply: true}); err != nil || run.Status != state.StatusOK {
		t.Fatalf("%+v %v", run, err)
	}
	if len(r.sent) != 1 || !strings.HasPrefix(r.sent[0], "digest | ") {
		t.Errorf("the digest, without the push: %v", r.sent)
	}
	if !r.since["atlas"].Equal(r.now.Add(-digestFirst)) {
		t.Errorf("it covers the last 7 days: %s", r.since["atlas"])
	}
	if m := r.d.marks(bg); !m.Delivered.Equal(weekly) || !m.Hosts["atlas"].Equal(weekly) {
		t.Errorf("the weekly digest's marks moved: %+v", m)
	}
}
