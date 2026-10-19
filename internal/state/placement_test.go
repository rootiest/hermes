// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"reflect"
	"testing"
)

func TestPlacementAndMarkersRoundTrip(t *testing.T) {
	d, _ := open(t)
	if got, err := d.Placements(ctx); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	a := Placement{Group: "a", Owner: "atlas", Epoch: 1, Since: ts(100), Reason: "home"}
	b := Placement{Group: "b", Owner: "heracles", Epoch: 1, Since: ts(100), Reason: "home"}
	for _, p := range []Placement{a, b} {
		if err := d.SetPlacement(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	a = Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: ts(200), Reason: "promoted"}
	if err := d.SetPlacement(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got, err := d.Placements(ctx); err != nil || !reflect.DeepEqual(got, map[string]Placement{"a": a, "b": b}) {
		t.Errorf("placements: %+v %v", got, err)
	}

	m1 := Marker{Host: "heracles", Present: true, Seen: ts(300)}
	m2 := Marker{Host: "atlas", Present: false, Seen: ts(301)}
	for _, m := range []Marker{{Host: "heracles", Seen: ts(1)}, m1, m2} {
		if err := d.SetMarker(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := d.Markers(ctx); err != nil || !reflect.DeepEqual(got, map[string]Marker{"heracles": m1, "atlas": m2}) {
		t.Errorf("markers: %+v %v", got, err)
	}
}

func TestUpgradeFrom8AddsPlacement(t *testing.T) {
	old, p := open(t)
	old.db.Exec(`DROP TABLE placement`)
	old.db.Exec(`DROP TABLE promoted_markers`)
	old.db.Exec(`DROP TABLE failover_shadow`)
	old.db.Exec(`DROP TABLE failover_events`)
	old.db.Exec(`DROP TABLE failover_plans`)
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`ALTER TABLE notify_messages DROP COLUMN event_json`)
	old.db.Exec(`PRAGMA user_version = 8`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer d.Close()
	if err := d.SetPlacement(ctx, Placement{Group: "a", Owner: "atlas", Epoch: 1, Since: ts(1)}); err != nil {
		t.Error(err)
	}
	if err := d.SetMarker(ctx, Marker{Host: "atlas", Seen: ts(1)}); err != nil {
		t.Error(err)
	}
}
