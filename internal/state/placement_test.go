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
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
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

// Every backup's word is kept with its host, the first backup's under the group as well, where a build from before that keeps it.
func TestABackupsWordIsKeptWithItsHost(t *testing.T) {
	d, _ := open(t)
	word := func(host string, first bool) (GroupMarker, bool) {
		t.Helper()
		words, err := d.GroupMarkers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return BackupWord(words, "c", host, first)
	}
	say := func(host string, first, present bool, at int64) {
		t.Helper()
		if err := d.SetBackupWord(ctx, GroupMarker{Group: "c", Host: host, Present: present, Seen: ts(at)}, first); err != nil {
			t.Fatal(err)
		}
	}
	// an earlier build's word of the first backup, a promotion, is not forgotten by the update, also while that host does not answer
	d.SetGroupMarker(ctx, GroupMarker{Group: "c", Present: true, Since: ts(2), Seen: ts(3)})
	say("atlas", false, false, 4)
	if err := d.ForgetWords(ctx, "c", []string{"heracles", "atlas"}); err != nil {
		t.Fatal(err)
	}
	if w, ok := word("heracles", true); !ok || !w.Present || !w.Since.Equal(ts(2)) {
		t.Errorf("the earlier build's word: %+v %v", w, ok)
	}
	say("heracles", true, false, 5)
	words, _ := d.GroupMarkers(ctx)
	if w, ok := words["c"]; !ok || w.Present || !w.Seen.Equal(ts(5)) {
		t.Errorf("an earlier build reads the first backup's word under the group: %+v %v", w, ok)
	}
	// rolled back for a while: what the earlier build heard later is the newer word
	d.SetGroupMarker(ctx, GroupMarker{Group: "c", Present: true, Seen: ts(6)})
	if w, _ := word("heracles", true); !w.Present {
		t.Errorf("the newer of the two: %+v", w)
	}
	say("heracles", true, true, 7)
	// the manifest changes: heracles is the home, atlas the first backup, hestia after it. Heracles's word is nobody's now
	if err := d.ForgetWords(ctx, "c", []string{"atlas", "hestia"}); err != nil {
		t.Fatal(err)
	}
	if w, ok := word("atlas", true); !ok || w.Present || !w.Seen.Equal(ts(4)) {
		t.Errorf("atlas's own word: %+v %v", w, ok)
	}
	if words, _ = d.GroupMarkers(ctx); len(words) != 1 {
		t.Errorf("heracles's words are dropped: %+v", words)
	}
	// the order of the backups changes: the shared row goes with the host whose word it is
	say("atlas", true, true, 8)
	if err := d.ForgetWords(ctx, "c", []string{"hestia", "atlas"}); err != nil {
		t.Fatal(err)
	}
	if w, ok := word("hestia", true); ok {
		t.Errorf("hestia was never heard: %+v", w)
	}
	if w, ok := word("atlas", false); !ok || !w.Present {
		t.Errorf("atlas's word stands: %+v %v", w, ok)
	}
}
