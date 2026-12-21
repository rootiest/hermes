// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"reflect"
	"testing"
	"time"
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

// docs/rollout/gitea-move.md: a host that is the first backup of two groups has a marker for each, so the word is kept per group. They live in the same table as
// the host rows (a new table would have bumped the schema, and a rolled-back Hermes refuses a schema it does not know), apart from them.
func TestGroupMarkersLiveBesideTheHostMarkers(t *testing.T) {
	d, _ := open(t)
	host := Marker{Host: "heracles", Present: true, Seen: ts(10)}
	a := GroupMarker{Group: "a", Present: false, Seen: ts(20)}
	c := GroupMarker{Group: "c", Present: true, Seen: ts(21)}
	for _, f := range []func() error{
		func() error { return d.SetMarker(ctx, host) },
		func() error { return d.SetGroupMarker(ctx, GroupMarker{Group: "a", Present: true, Seen: ts(1)}) },
		func() error { return d.SetGroupMarker(ctx, a) },
		func() error { return d.SetGroupMarker(ctx, c) },
	} {
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := d.GroupMarkers(ctx); err != nil || !reflect.DeepEqual(got, map[string]GroupMarker{"a": a, "c": c}) {
		t.Errorf("group markers: %+v %v", got, err)
	}
	if got, err := d.Markers(ctx); err != nil || !reflect.DeepEqual(got, map[string]Marker{"heracles": host}) {
		t.Errorf("the host rows do not include the group rows: %+v %v", got, err)
	}
}

// docs/rollout/second-backup.md: a group's later backup has a word of its own beside the first backup's, and a word keeps the promotion's time in the present column
// (non-zero is present to a build that knows only present or not).
func TestAWordPerBackupWithThePromotionsTime(t *testing.T) {
	d, _ := open(t)
	first := GroupMarker{Group: "c", Present: true, Since: ts(5), Seen: ts(30)}
	later := GroupMarker{Group: "c", Host: "atlas", Present: true, Since: ts(9), Seen: ts(31)}
	untimed := GroupMarker{Group: "a", Present: true, Seen: ts(32)}
	absent := GroupMarker{Group: "b", Host: "hestia", Since: ts(7), Seen: ts(33)} // a time without the marker is not kept
	for _, m := range []GroupMarker{first, later, untimed, absent} {
		if err := d.SetGroupMarker(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	absent.Since = time.Time{}
	want := map[string]GroupMarker{"c": first, "c@atlas": later, "a": untimed, "b@hestia": absent}
	if got, err := d.GroupMarkers(ctx); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("words: %+v %v", got, err)
	}
	var raw int64
	if err := d.db.QueryRowContext(ctx, `SELECT present FROM promoted_markers WHERE host = 'g/c@atlas'`).Scan(&raw); err != nil || raw != ts(9).Unix() {
		t.Errorf("the later backup's row: %d %v", raw, err)
	}
}
