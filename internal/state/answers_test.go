// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestFailoverAnswers(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	t0 := time.Date(2026, 10, 19, 19, 0, 0, 0, time.UTC)
	for _, a := range []FailoverAnswer{
		{Group: "a", Request: "r1", Verb: "reject", At: t0.Add(time.Minute), By: "phone", Channel: "ntfy"},
		{Group: "a", Request: "r1", Verb: "allow", At: t0, By: "phone", Channel: "ntfy"},
		{Group: "a", Request: "r2", Verb: "allow", At: t0},
		{Group: "b", Request: "r1", Verb: "allow", At: t0},
	} {
		if err := db.RecordFailoverAnswer(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.FailoverAnswers(ctx, "a", "r1")
	if err != nil || len(got) != 2 || got[0].Verb != "allow" || got[1].Verb != "reject" || !got[1].At.Equal(t0.Add(time.Minute)) || got[0].By != "phone" || got[0].Channel != "ntfy" {
		t.Errorf("the request's answers, oldest first: %+v %v", got, err)
	}
	if got, _ := db.FailoverAnswers(ctx, "a", "r9"); len(got) != 0 {
		t.Errorf("none: %+v", got)
	}
}

func TestUpgradeFrom11AddsAnswers(t *testing.T) {
	old, p := open(t)
	old.db.Exec(`DROP TABLE failover_answers`)
	old.db.Exec(`ALTER TABLE notify_messages DROP COLUMN event_json`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 11`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.RecordFailoverAnswer(context.Background(), FailoverAnswer{Group: "a", Request: "r", Verb: "allow", At: time.Now()}); err != nil {
		t.Errorf("the table is there after the upgrade: %v", err)
	}
}

func TestUpgradeFrom12KeepsAQueuedMessagesEvent(t *testing.T) {
	old, p := open(t)
	ctx := context.Background()
	if _, err := old.RecordNotify(ctx, NotifyMessage{Created: time.Now(), Severity: "info", Body: "before", Status: NotifyDelivered}); err != nil {
		t.Fatal(err)
	}
	old.db.Exec(`ALTER TABLE notify_messages DROP COLUMN event_json`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 12`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	id, err := d.RecordNotify(ctx, NotifyMessage{Created: time.Now(), Severity: "info", Body: "after", Status: NotifyQueued, NextRetry: time.Now(), Expires: time.Now().Add(time.Hour), EventJSON: `{"event":"e"}`})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := d.Notifications(ctx, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("%+v %v", rows, err)
	}
	for _, r := range rows {
		if want := map[bool]string{true: `{"event":"e"}`, false: ""}[r.ID == id]; r.EventJSON != want {
			t.Errorf("%d: %q", r.ID, r.EventJSON)
		}
	}
}
