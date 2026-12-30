// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import "testing"

func TestShadowStateAndEvents(t *testing.T) {
	d, _ := open(t)
	if s, _, err := d.LoadShadow(ctx, "a"); s != nil || err != nil {
		t.Fatalf("none yet: %s %v", s, err)
	}
	d.SaveShadow(ctx, "a", []byte(`{"x":1}`), ts(10))
	d.SaveShadow(ctx, "a", []byte(`{"x":2}`), ts(20))
	if s, at, err := d.LoadShadow(ctx, "a"); string(s) != `{"x":2}` || !at.Equal(ts(20)) || err != nil {
		t.Errorf("state: %s %v %v", s, at, err)
	}
	for i, e := range []FailoverEvent{{Group: "a", At: ts(100), Kind: "checks", Detail: "http=down"}, {Group: "b", At: ts(101), Kind: "ask"},
		{Group: "a", At: ts(102), Kind: "ask", Detail: "promote r1"}, {Group: "a", At: ts(200), Kind: "promote"}} {
		if err := d.RecordFailoverEvent(ctx, e); err != nil {
			t.Fatal(i, err)
		}
	}
	all, _ := d.FailoverEvents(ctx, "", ts(0), 0)
	a, _ := d.FailoverEvents(ctx, "a", ts(101), 0)
	last, _ := d.FailoverEvents(ctx, "a", ts(0), 2)
	if len(all) != 4 || len(a) != 2 || a[0].Kind != "ask" || a[1].Kind != "promote" || len(last) != 2 || last[0].Detail != "promote r1" {
		t.Errorf("all %+v\na %+v\nlast %+v", all, a, last)
	}
	if n, _ := d.PruneFailoverEvents(ctx, ts(102)); n != 2 {
		t.Errorf("pruned %d", n)
	}
}

func TestUpgradeFrom9AddsTheShadowTables(t *testing.T) {
	old, p := open(t)
	old.db.Exec(`DROP TABLE failover_shadow`)
	old.db.Exec(`DROP TABLE failover_events`)
	old.db.Exec(`DROP TABLE failover_plans`)
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`ALTER TABLE notify_messages DROP COLUMN event_json`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 9`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.SaveShadow(ctx, "a", []byte(`{}`), ts(1)); err != nil {
		t.Error(err)
	}
}
