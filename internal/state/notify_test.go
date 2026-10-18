// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"path/filepath"
	"testing"
)

func msg(id int, sev, key, status string, at int64) NotifyMessage {
	return NotifyMessage{Created: ts(at), Source: "h1", Severity: sev, Route: "default", Key: key, Title: "t", Body: "b", Tags: []string{"warning"}, Status: status}
}

func TestMigrationFromSchemaFiveAddsTheNotificationLog(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	old, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	old.RecordReplicaRun(ctx, ReplicaRun{Service: "s", Subject: "x.db", Kind: "sqlite", Started: ts(1), Finished: ts(2), Verdict: VerdictMatch})
	old.db.Exec(`DROP TABLE notify_attempts`)
	old.db.Exec(`DROP TABLE notify_messages`)
	old.db.Exec(`PRAGMA user_version = 5`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer d.Close()
	if runs, _ := d.ReplicaRuns(ctx, "s", "", ts(0), 5); len(runs) != 1 {
		t.Error("the evidence of the shadow week survives the upgrade")
	}
	if _, err := d.RecordNotify(ctx, msg(1, "info", "", NotifyDelivered, 5)); err != nil {
		t.Errorf("the notification tables exist after the upgrade: %v", err)
	}
}

func TestNotificationsRoundTripNewestFirstWithAttempts(t *testing.T) {
	d, _ := open(t)
	a := msg(1, "warn", "k", NotifyFailed, 100)
	a.LastError = "n: down"
	a.Attempts = []NotifyAttempt{{At: ts(100), Notifier: "n", Endpoint: "http://a", Error: "refused"}, {At: ts(101), Notifier: "n", Endpoint: "http://b", OK: true}}
	b := msg(2, "info", "", NotifyDelivered, 200)
	for _, m := range []NotifyMessage{a, b} {
		if _, err := d.RecordNotify(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.Notifications(ctx, 10)
	if err != nil || len(got) != 2 || got[0].Severity != "info" || got[1].Severity != "warn" {
		t.Fatalf("newest first: %+v %v", got, err)
	}
	g := got[1]
	if g.Key != "k" || g.Status != NotifyFailed || g.LastError != "n: down" || len(g.Tags) != 1 || g.Tags[0] != "warning" || len(g.Attempts) != 2 ||
		g.Attempts[0].OK || g.Attempts[0].Error != "refused" || !g.Attempts[1].OK || g.Attempts[1].Endpoint != "http://b" || !g.Created.Equal(ts(100)) {
		t.Errorf("%+v", g)
	}
	if one, _ := d.Notifications(ctx, 1); len(one) != 1 || one[0].Severity != "info" {
		t.Errorf("limit: %+v", one)
	}
}

func TestDedupeLooksAtKeySeverityStatusAndWindow(t *testing.T) {
	d, _ := open(t)
	id, _ := d.RecordNotify(ctx, msg(1, "warn", "k", NotifyDelivered, 100))
	d.RecordNotify(ctx, msg(2, "warn", "failed-key", NotifyFailed, 100))
	d.RecordNotify(ctx, msg(3, "warn", "k", NotifySuppressed, 110))
	got, n, dup, err := d.CheckDedupe(ctx, "k", "warn", ts(50))
	if err != nil || !dup || got != id || n != 1 {
		t.Fatalf("a delivered message with the key and severity: %d %d %v %v", got, n, dup, err)
	}
	if _, n, _, _ := d.CheckDedupe(ctx, "k", "warn", ts(50)); n != 2 {
		t.Errorf("the count goes up on the delivered message: %d", n)
	}
	for name, c := range map[string]struct {
		key, sev string
		since    int64
	}{"another severity": {"k", "critical", 50}, "another key": {"x", "warn", 50}, "no key": {"", "warn", 50}, "a failed message": {"failed-key", "warn", 50}, "outside the window": {"k", "warn", 101}} {
		if _, _, dup, err := d.CheckDedupe(ctx, c.key, c.sev, ts(c.since)); err != nil || dup {
			t.Errorf("%s is not a duplicate: %v %v", name, dup, err)
		}
	}
	got2, _ := d.Notifications(ctx, 10)
	for _, m := range got2 {
		if m.ID == id && m.SuppressedCount != 2 {
			t.Errorf("%+v", m)
		}
	}
}

func TestCountSentCountsDeliveredMessages(t *testing.T) {
	d, _ := open(t)
	for i, m := range []NotifyMessage{msg(1, "info", "a", NotifyDelivered, 100), msg(2, "info", "a", NotifyDelivered, 200), msg(3, "info", "b", NotifyDelivered, 200),
		msg(4, "info", "a", NotifyFailed, 200), msg(5, "info", "a", NotifySuppressed, 200), msg(6, "info", "a", NotifyRateLimited, 200)} {
		if _, err := d.RecordNotify(ctx, m); err != nil {
			t.Fatal(i, err)
		}
	}
	if n, _ := d.CountSent(ctx, "a", ts(150)); n != 1 {
		t.Errorf("only delivered ones count, inside the window, for the key: %d", n)
	}
	if n, _ := d.CountSent(ctx, "", ts(150)); n != 2 {
		t.Errorf("globally: %d", n)
	}
	if n, _ := d.CountSent(ctx, "a", ts(0)); n != 2 {
		t.Errorf("wider window: %d", n)
	}
}

func TestPruneNotificationsTakesTheAttemptsToo(t *testing.T) {
	d, _ := open(t)
	old := msg(1, "info", "", NotifyDelivered, 100)
	old.Attempts = []NotifyAttempt{{At: ts(100), Notifier: "n", Endpoint: "e", OK: true}}
	d.RecordNotify(ctx, old)
	d.RecordNotify(ctx, msg(2, "info", "", NotifyDelivered, 300))
	n, err := d.PruneNotifications(ctx, ts(200))
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	var left int
	d.db.QueryRow(`SELECT COUNT(*) FROM notify_attempts`).Scan(&left)
	if got, _ := d.Notifications(ctx, 10); len(got) != 1 || left != 0 {
		t.Errorf("messages %d, attempts left %d", len(got), left)
	}
}
