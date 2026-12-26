// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package fence

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var t0 = time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

func TestTheDecision(t *testing.T) {
	base := Facts{Promoted: true, Heard: t0.Add(-30 * time.Second), Since: t0.Add(-10 * time.Minute), Now: t0}
	p := DefaultParams
	for name, c := range map[string]struct {
		mod  func(*Facts)
		stop bool
		why  string
	}{
		"the backup holds the group":      {func(*Facts) {}, true, "backup holds"},
		"the group is at home":            {func(f *Facts) { f.Promoted = false }, false, "at home"},
		"the kill switch":                 {func(f *Facts) { f.Killed = true }, false, "kill switch"},
		"never heard from":                {func(f *Facts) { f.Heard = time.Time{} }, false, "fail static"},
		"heard too long ago":              {func(f *Facts) { f.Heard = t0.Add(-3 * time.Minute) }, false, "fail static"},
		"heard just inside the allowance": {func(f *Facts) { f.Heard = t0.Add(-2 * time.Minute) }, true, ""},
		"a promotion that is new":         {func(f *Facts) { f.Since = t0.Add(-30 * time.Second) }, false, "new"},
		"the receive has begun":           {func(f *Facts) { f.ReceiveHolds = true }, false, "receive"},
	} {
		f := base
		c.mod(&f)
		d := Decide(f, p)
		if d.Stop != c.stop || !strings.Contains(d.Why, c.why) {
			t.Errorf("%s: %+v, want stop=%v %q", name, d, c.stop, c.why)
		}
	}
}

// rig is a fence on Heracles, home of group b, whose backup is Atlas.
type rig struct {
	f       *Fence
	db      *state.DB
	copies  []Copy
	stopped [][]Copy
	notes   []Note
	events  []string
	stopErr error
	said    Said  // what the host that holds the group answers when it is asked
	askErr  error // or why it does not
	asked   []string
	killed  bool
	now     time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := &rig{db: db, now: t0, said: Said{Marker: true, Copies: CopiesRun}, copies: []Copy{{Service: "hub", Dir: "docker/hub", Compose: "hub-support"}}}
	r.f = &Fence{Group: "b", Home: "heracles", Backups: []string{"atlas"}, Mode: ModeOn, Params: DefaultParams, DB: db,
		Copies: func(context.Context) ([]Copy, error) { return r.copies, nil },
		Stop: func(_ context.Context, c []Copy) error {
			if r.stopErr != nil {
				return r.stopErr
			}
			r.stopped = append(r.stopped, c)
			r.copies = nil // stopped
			return nil
		},
		Ask: func(_ context.Context, host string) (Said, error) {
			r.asked = append(r.asked, host)
			return r.said, r.askErr
		},
		Killed: func() bool { return r.killed },
		Notify: func(n Note) { r.notes = append(r.notes, n) },
		Record: func(_ context.Context, kind, detail string) { r.events = append(r.events, kind+": "+detail) },
		Now:    func() time.Time { return r.now }}
	return r
}

// promoted records a placement that says atlas holds group b since `since`, and a marker heard `heard` ago.
func (r *rig) promoted(t *testing.T, since time.Duration, heard time.Duration) {
	t.Helper()
	ctx := context.Background()
	if err := r.db.SetPlacement(ctx, state.Placement{Group: "b", Owner: "atlas", Epoch: 2, Since: r.now.Add(-since), Reason: "promoted"}); err != nil {
		t.Fatal(err)
	}
	if err := r.db.SetGroupMarker(ctx, state.GroupMarker{Group: "b", Present: true, Seen: r.now.Add(-heard)}); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) check(t *testing.T) string {
	t.Helper()
	out, err := r.f.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTheFenceStopsTheHomesCopiesOnceAndTellsTheOwner(t *testing.T) {
	r := newRig(t)
	r.promoted(t, 10*time.Minute, 20*time.Second)
	if got := r.check(t); !strings.HasPrefix(got, "stopped hub/hub-support") {
		t.Fatalf("%q", got)
	}
	if len(r.stopped) != 1 || len(r.notes) != 1 || !strings.Contains(r.notes[0].Title, "stale copies were stopped while atlas serves group b") {
		t.Errorf("stopped once and told once: %v %v", r.stopped, r.notes)
	}
	if len(r.events) != 1 || !strings.HasPrefix(r.events[0], "fence: stopped hub/hub-support") {
		t.Errorf("recorded: %v", r.events)
	}
	if got := r.check(t); !strings.Contains(got, "none of its copies runs here") || len(r.stopped) != 1 || len(r.notes) != 1 {
		t.Errorf("a second look finds nothing running: it does not stop or tell again: %q", got)
	}
}

func TestTheFenceActsOnlyOnAFreshAnswerAndNeverOnWhatItIsNotSure(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*testing.T, *rig)
		want  string
	}{
		"the group is at home": {func(t *testing.T, r *rig) {
			r.db.SetPlacement(context.Background(), state.Placement{Group: "b", Owner: "heracles", Epoch: 1, Since: r.now.Add(-time.Hour)})
			r.db.SetGroupMarker(context.Background(), state.GroupMarker{Group: "b", Present: false, Seen: r.now})
		}, "at home"},
		"nothing recorded yet":   {func(*testing.T, *rig) {}, "at home"},
		"the answer is stale":    {func(t *testing.T, r *rig) { r.promoted(t, time.Hour, 10*time.Minute) }, "fail static"},
		"the promotion is new":   {func(t *testing.T, r *rig) { r.promoted(t, 20*time.Second, 10*time.Second) }, "new"},
		"the kill switch is set": {func(t *testing.T, r *rig) { r.promoted(t, time.Hour, time.Second); r.killed = true }, "kill switch"},
		"the marker was seen, then gone": {func(t *testing.T, r *rig) {
			r.promoted(t, time.Hour, time.Second)
			r.db.SetGroupMarker(context.Background(), state.GroupMarker{Group: "b", Present: false, Seen: r.now})
		}, "fail static"}, // placement says promoted, but the last answer says no marker: nothing fresh says it holds
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			c.setup(t, r)
			if got := r.check(t); !strings.Contains(got, c.want) || len(r.stopped) != 0 || len(r.notes) != 0 {
				t.Errorf("it stops nothing: %q %v", got, r.stopped)
			}
		})
	}
}

func TestAReceiveOfThisPromotionLeavesTheHomeAlone(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		status string
		holds  bool
	}{
		"running":                              {state.PlanRunning, true},
		"done":                                 {state.PlanDone, true},
		"failed (past its point of no return)": {state.PlanFailed, true},
		"undone (the home's copies were left stopped)": {state.PlanUndone, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.promoted(t, 30*time.Minute, 5*time.Second)
			p := state.Plan{ID: "b-receive-x", Group: "b", Kind: "receive", Steps: []string{"s"}, Created: r.now.Add(-5 * time.Minute)}
			if err := r.db.CreatePlan(ctx, p); err != nil {
				t.Fatal(err)
			}
			if c.status != state.PlanRunning {
				if err := r.db.UpdatePlan(ctx, p.ID, 1, c.status, "", r.now); err != nil {
					t.Fatal(err)
				}
			}
			got := r.check(t)
			if c.holds && (len(r.stopped) != 0 || !strings.Contains(got, "receive")) {
				t.Errorf("a receive of this promotion holds the group: %q %v", got, r.stopped)
			}
			if !c.holds && len(r.stopped) != 1 {
				t.Errorf("an undone receive does not: %q", got)
			}
		})
	}
	// a receive from an EARLIER promotion (before the placement changed) says nothing about this one
	r := newRig(t)
	r.promoted(t, 30*time.Minute, 5*time.Second)
	old := state.Plan{ID: "b-receive-old", Group: "b", Kind: "receive", Steps: []string{"s"}, Created: r.now.Add(-5 * time.Hour)}
	r.db.CreatePlan(ctx, old)
	r.db.UpdatePlan(ctx, old.ID, 1, state.PlanDone, "", r.now.Add(-5*time.Hour))
	r.check(t)
	if len(r.stopped) != 1 {
		t.Error("an old promotion's receive does not hold this one")
	}
	// and a plan of another kind or group does not either
	r = newRig(t)
	r.promoted(t, 30*time.Minute, 5*time.Second)
	r.db.CreatePlan(ctx, state.Plan{ID: "b-promote-x", Group: "b", Kind: "promote", Steps: []string{"s"}, Created: r.now.Add(-5 * time.Minute)})
	r.db.CreatePlan(ctx, state.Plan{ID: "a-receive-x", Group: "a", Kind: "receive", Steps: []string{"s"}, Created: r.now.Add(-5 * time.Minute)})
	r.check(t)
	if len(r.stopped) != 1 {
		t.Error("only this group's receive holds it")
	}
}

func TestADryRunSaysWhatItWouldStopOncePerChangeAndStopsNothing(t *testing.T) {
	r := newRig(t)
	r.f.Mode = "" // the default
	r.promoted(t, 10*time.Minute, 5*time.Second)
	for i := 0; i < 3; i++ {
		if got := r.check(t); !strings.HasPrefix(got, "dry run: would stop hub/hub-support") {
			t.Fatalf("%q", got)
		}
	}
	if len(r.stopped) != 0 || len(r.notes) != 0 || len(r.events) != 1 || !strings.Contains(r.events[0], "would stop (dry run)") {
		t.Errorf("nothing stopped or told, said once: %v %v %v", r.stopped, r.notes, r.events)
	}
	r.copies = append(r.copies, Copy{Service: "gitea", Compose: "gitea"})
	r.check(t)
	if len(r.events) != 2 {
		t.Errorf("a change in what runs is said again: %v", r.events)
	}
}

func TestAFailedStopIsRecordedAndTriedAgainWithoutTellingTheOwnerItWorked(t *testing.T) {
	r := newRig(t)
	r.promoted(t, 10*time.Minute, 5*time.Second)
	r.stopErr = errors.New("docker is not answering")
	if _, err := r.f.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "docker is not answering") {
		t.Fatalf("%v", err)
	}
	if len(r.notes) != 0 || len(r.events) != 1 || !strings.Contains(r.events[0], "failed (tried again") {
		t.Errorf("no 'stopped' notice for a stop that did not happen: %v %v", r.notes, r.events)
	}
	r.stopErr = nil
	if got := r.check(t); !strings.HasPrefix(got, "stopped") || len(r.notes) != 1 {
		t.Errorf("the next look stops them: %q", got)
	}
}

func TestTheFenceFollowsTheKillSwitchLive(t *testing.T) {
	r := newRig(t)
	r.promoted(t, time.Hour, time.Second)
	r.killed = true
	if r.check(t); len(r.stopped) != 0 {
		t.Fatal("killed: nothing")
	}
	r.killed = false
	if r.check(t); len(r.stopped) != 1 {
		t.Error("and it acts again when the switch is off")
	}
}

// The fence reads the group's marker as the backup last said it (docs/rollout/gitea-move.md: a host that backs up two groups has one each). A row kept by host, from
// before group markers, is one word for every group the host backs up, and is not read: no word about the group is not heard.
func TestTheFenceReadsTheGroupsOwnMarker(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	// only the old host row: atlas has its marker, heard a minute ago
	if err := r.db.SetMarker(ctx, state.Marker{Host: "atlas", Present: true, Seen: r.now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	f, err := r.f.Facts(ctx)
	if err != nil || !f.Heard.IsZero() {
		t.Fatalf("the host row alone is not read: %+v %v", f, err)
	}
	if err := r.db.SetGroupMarker(ctx, state.GroupMarker{Group: "b", Present: false, Seen: r.now}); err != nil {
		t.Fatal(err)
	}
	if f, err = r.f.Facts(ctx); err != nil || !f.Heard.IsZero() {
		t.Errorf("a group row that says no marker: %+v %v", f, err)
	}
	heard := r.now.Add(-2 * time.Minute)
	if err := r.db.SetGroupMarker(ctx, state.GroupMarker{Group: "b", Present: true, Seen: heard}); err != nil {
		t.Fatal(err)
	}
	if f, err = r.f.Facts(ctx); err != nil || !f.Heard.Equal(heard) {
		t.Errorf("the group row's time: %+v %v", f, err)
	}
	if err := r.db.SetGroupMarker(ctx, state.GroupMarker{Group: "a", Present: true, Seen: r.now}); err != nil {
		t.Fatal(err)
	}
	if f, err = r.f.Facts(ctx); err != nil || !f.Heard.Equal(heard) {
		t.Errorf("another group's word is not this group's: %+v %v", f, err)
	}
}

// docs/rollout/second-backup.md: with two backups the fence reads the owner's word, which for a later backup is kept under the group and host. The first backup's word
// says nothing of a promotion to the second, and the fence names the owner.
func TestTheFenceReadsTheOwnersWord(t *testing.T) {
	r := newRig(t)
	r.f.Backups = []string{"atlas", "iolaus"}
	ctx := context.Background()
	if err := r.db.SetPlacement(ctx, state.Placement{Group: "b", Owner: "iolaus", Epoch: 2, Since: r.now.Add(-5 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	// the first backup's word that it has the marker (a race, docs/rollout/second-backup.md D3) is not the owner's
	if err := r.db.SetGroupMarker(ctx, state.GroupMarker{Group: "b", Present: true, Seen: r.now}); err != nil {
		t.Fatal(err)
	}
	if out := r.check(t); len(r.stopped) != 0 || !strings.Contains(out, "not been heard") {
		t.Fatalf("iolaus's word is not heard yet: %s", out)
	}
	if err := r.db.SetGroupMarker(ctx, state.GroupMarker{Group: "b", Host: "iolaus", Present: true, Seen: r.now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	r.check(t)
	if len(r.stopped) != 1 || len(r.notes) != 1 || !strings.Contains(r.notes[0].Title, "while iolaus serves group b") {
		t.Errorf("stopped once, the owner named: %v %+v", r.stopped, r.notes)
	}
}

// The stored word can be older than the end of the promotion: the host that is said to hold the group is asked right before a stop.
func TestTheOwnerIsAskedRightBeforeAStop(t *testing.T) {
	for name, c := range map[string]struct {
		said Said
		err  error
		stop bool
		why  string
	}{
		"it holds the group and serves":                   {Said{true, CopiesRun}, nil, true, "stopped"},
		"its marker is gone: a move undone just now":      {Said{false, CopiesUnsaid}, nil, false, "does not hold the group"},
		"its marker is there and none of its copies runs": {Said{true, CopiesStopped}, nil, false, "none of its copies runs"},
		"it cannot be asked":                              {Said{}, errors.New("no route"), false, "cannot be asked"},
		"an error is no answer, whatever came with it":    {Said{true, CopiesRun}, errors.New("cut short"), false, "cannot be asked"},
		"an older Hermes, or a Docker that is silent":     {Said{true, CopiesUnsaid}, nil, true, "stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.promoted(t, 10*time.Minute, 90*time.Second)
			r.said, r.askErr = c.said, c.err
			got := r.check(t)
			if (len(r.stopped) == 1) != c.stop || !strings.Contains(got, c.why) || len(r.asked) != 1 || r.asked[0] != "atlas" {
				t.Fatalf("%q, stopped %v, asked %v", got, r.stopped, r.asked)
			}
			if c.stop {
				return
			}
			r.check(t)
			if len(r.events) != 1 || !strings.Contains(r.events[0], "left hub/hub-support running") || len(r.notes) != 0 {
				t.Errorf("recorded once, and nobody told of a stop: %v %v", r.events, r.notes)
			}
			// it is asked again at every look: once it says that it serves, the stale copies here are stopped
			r.said, r.askErr = Said{true, CopiesRun}, nil
			if got := r.check(t); !strings.HasPrefix(got, "stopped") {
				t.Errorf("%q", got)
			}
		})
	}
}

// A home that starts again while a backup holds the group, and reaches it only after a while: nothing on the old word, the stop once it answers.
func TestAHomeThatComesBackIsStoppedOnceItReachesTheOwner(t *testing.T) {
	r := newRig(t)
	r.promoted(t, 3*time.Hour, 2*time.Hour) // recorded before the reboot
	r.askErr = errors.New("no route")
	if got := r.check(t); !strings.Contains(got, "fail static") || len(r.asked) != 0 {
		t.Fatalf("not heard since: %q %v", got, r.asked)
	}
	r.now = r.now.Add(20 * time.Minute)
	r.askErr = nil
	if err := r.db.SetBackupWord(context.Background(), state.GroupMarker{Group: "b", Host: "atlas", Present: true, Seen: r.now}, true); err != nil {
		t.Fatal(err)
	}
	if got := r.check(t); !strings.HasPrefix(got, "stopped") {
		t.Errorf("heard again: %q", got)
	}
}

// The new home of a group that was moved: the word of the host that is the home now, from when it was the first backup, is not the word of the first
// backup of today.
func TestAnotherHostsWordIsNotTheFirstBackups(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	if err := r.db.SetBackupWord(ctx, state.GroupMarker{Group: "b", Host: "heracles", Present: true, Seen: r.now}, true); err != nil { // heracles was the backup
		t.Fatal(err)
	}
	if err := r.db.ForgetWords(ctx, "b", []string{"atlas"}); err != nil {
		t.Fatal(err)
	}
	r.db.SetPlacement(ctx, state.Placement{Group: "b", Owner: "atlas", Epoch: 2, Since: r.now.Add(-10 * time.Minute)})
	if f, err := r.f.Facts(ctx); err != nil || !f.Heard.IsZero() {
		t.Errorf("atlas was never heard: %+v %v", f, err)
	}
}
