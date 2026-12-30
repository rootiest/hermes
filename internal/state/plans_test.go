// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"reflect"
	"testing"
)

func TestPlans(t *testing.T) {
	d, _ := open(t)
	p := Plan{ID: "p1", Group: "a", Kind: "promote", Steps: []string{"pin", "marker", "start gitea"}, Created: ts(100)}
	if err := d.CreatePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := d.CreatePlan(ctx, p); err == nil {
		t.Error("an id is used once")
	}
	if err := d.UpdatePlan(ctx, "p1", 2, PlanRunning, "", ts(110)); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdatePlan(ctx, "nope", 1, PlanDone, "", ts(110)); err == nil {
		t.Error("an unknown plan")
	}
	got, err := d.RunningPlan(ctx, "a")
	want := p
	want.Done, want.Status, want.Updated = 2, PlanRunning, ts(110)
	if err != nil || got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("running: %+v %v", got, err)
	}
	if none, _ := d.RunningPlan(ctx, "b"); none != nil {
		t.Errorf("group b has none: %+v", none)
	}
	d.UpdatePlan(ctx, "p1", 3, PlanDone, "", ts(120))
	if none, _ := d.RunningPlan(ctx, "a"); none != nil {
		t.Errorf("done is not running: %+v", none)
	}
	d.CreatePlan(ctx, Plan{ID: "p2", Group: "a", Kind: "failback", Steps: []string{"x"}, Created: ts(200)})
	d.UpdatePlan(ctx, "p2", 0, PlanUndone, "x failed", ts(201))
	list, _ := d.Plans(ctx, "a", 10)
	if len(list) != 2 || list[0].ID != "p2" || list[0].Error != "x failed" || list[1].Status != PlanDone {
		t.Errorf("list: %+v", list)
	}
	if g, _ := d.GetPlan(ctx, "p1"); g == nil || g.Done != 3 {
		t.Errorf("get: %+v", g)
	}
	if g, _ := d.GetPlan(ctx, "zz"); g != nil {
		t.Errorf("get unknown: %+v", g)
	}
}

func TestUpgradeFrom10AddsPlans(t *testing.T) {
	old, p := open(t)
	old.db.Exec(`DROP TABLE failover_plans`)
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`ALTER TABLE notify_messages DROP COLUMN event_json`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 10`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.CreatePlan(ctx, Plan{ID: "x", Group: "a", Kind: "promote", Steps: []string{}, Created: ts(1)}); err != nil {
		t.Error(err)
	}
}

// Only the last plan of a group or service holds it, and only an update's counts here.
func TestStuckUpdatesAreTheLastPlansThatNeedSomething(t *testing.T) {
	d, _ := open(t)
	for i, p := range []Plan{
		{ID: "u1", Group: "service:notes", Kind: "update", Status: PlanFailed},
		{ID: "u2", Group: "service:notes", Kind: "update", Status: PlanDone},
		{ID: "u3", Group: "service:chat", Kind: "update", Status: PlanUndone},
		{ID: "u4", Group: "service:chat", Kind: "update", Status: PlanFailed},
		{ID: "u5", Group: "service:push", Kind: "update-rollback", Status: PlanRunning},
		{ID: "u6", Group: "a", Kind: "failback", Status: PlanFailed},
	} {
		p.Steps, p.Created = []string{"x"}, ts(int64(100+i))
		if err := d.CreatePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err := d.UpdatePlan(ctx, p.ID, 0, p.Status, "", ts(int64(100+i))); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.StuckUpdates(ctx)
	if err != nil || len(got) != 2 || got[0].ID != "u5" || got[1].ID != "u4" {
		t.Errorf("%+v %v", got, err)
	}
}
