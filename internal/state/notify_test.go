// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"path/filepath"
	"testing"
	"time"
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
	old.db.Exec(`DROP TABLE action_nonces`)
	old.db.Exec(`DROP TABLE placement`)
	old.db.Exec(`DROP TABLE promoted_markers`)
	old.db.Exec(`DROP TABLE failover_shadow`)
	old.db.Exec(`DROP TABLE failover_events`)
	old.db.Exec(`DROP TABLE failover_plans`)
	old.db.Exec(`DROP TABLE notify_attempts`)
	old.db.Exec(`DROP TABLE notify_messages`)
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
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
	d.RecordNotify(ctx, msg(9, "warn", "waiting-key", NotifyQueued, 100))
	d.RecordNotify(ctx, msg(9, "warn", "gone-key", NotifyExpired, 100))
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
	}{"another severity": {"k", "critical", 50}, "another key": {"x", "warn", 50}, "no key": {"", "warn", 50}, "a failed message": {"failed-key", "warn", 50}, "an expired message": {"gone-key", "warn", 50}, "outside the window": {"k", "warn", 101}} {
		if _, _, dup, err := d.CheckDedupe(ctx, c.key, c.sev, ts(c.since)); err != nil || dup {
			t.Errorf("%s is not a duplicate: %v %v", name, dup, err)
		}
	}
	if _, _, dup, _ := d.CheckDedupe(ctx, "waiting-key", "warn", ts(50)); !dup {
		t.Error("a queued message is on its way: its duplicates are suppressed, or a flapping alert fills the outbox")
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
		msg(4, "info", "a", NotifyFailed, 200), msg(5, "info", "a", NotifySuppressed, 200), msg(6, "info", "a", NotifyRateLimited, 200), msg(7, "info", "a", NotifyExpired, 200)} {
		if _, err := d.RecordNotify(ctx, m); err != nil {
			t.Fatal(i, err)
		}
	}
	if n, _ := d.CountSent(ctx, "a", ts(150)); n != 1 {
		t.Errorf("only delivered ones count, inside the window, for the key: %d", n)
	}
	q := msg(8, "info", "a", NotifyQueued, 200)
	d.RecordNotify(ctx, q)
	if n, _ := d.CountSent(ctx, "a", ts(150)); n != 2 {
		t.Errorf("a queued message is on its way and counts: %d", n)
	}
	if n, _ := d.CountSent(ctx, "", ts(150)); n != 3 {
		t.Errorf("globally: %d", n)
	}
	if n, _ := d.CountSent(ctx, "a", ts(0)); n != 3 {
		t.Errorf("wider window: %d", n)
	}
}

func TestPruneNeverTakesAQueuedMessage(t *testing.T) {
	d, _ := open(t)
	d.RecordNotify(ctx, msg(1, "warn", "", NotifyQueued, 100))
	d.RecordNotify(ctx, msg(2, "warn", "", NotifyExpired, 100))
	if n, _ := d.PruneNotifications(ctx, ts(200)); n != 1 {
		t.Errorf("only the expired one goes: %d", n)
	}
	if got, _ := d.Notifications(ctx, 10); len(got) != 1 || got[0].Status != NotifyQueued {
		t.Errorf("%+v", got)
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

func TestMigrationFromSchemaSixAddsTheOutboxColumnsAndKeepsTheLog(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	old, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := old.RecordNotify(ctx, msg(1, "warn", "k", NotifyDelivered, 100))
	// a schema 6 database: the log without the outbox columns
	old.db.Exec(`DROP INDEX notify_by_origin`)
	old.db.Exec(`DROP INDEX notify_outbox`)
	old.db.Exec(`DROP TABLE action_nonces`)
	old.db.Exec(`DROP TABLE placement`)
	old.db.Exec(`DROP TABLE promoted_markers`)
	old.db.Exec(`DROP TABLE failover_shadow`)
	old.db.Exec(`DROP TABLE failover_events`)
	old.db.Exec(`DROP TABLE failover_plans`)
	for _, col := range []string{"actions_json", "origin_id", "next_retry", "retries", "expires"} {
		if _, err := old.db.Exec(`ALTER TABLE notify_messages DROP COLUMN ` + col); err != nil {
			t.Fatal(err)
		}
	}
	old.db.Exec(`DROP TABLE IF EXISTS failover_answers`)
	old.db.Exec(`ALTER TABLE notify_messages DROP COLUMN event_json`)
	old.db.Exec(`DROP TABLE device_windows`)
	old.db.Exec(`DROP TABLE devices`)
	old.db.Exec(`DROP TABLE device_events`)
	old.db.Exec(`PRAGMA user_version = 6`)
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer d.Close()
	got, _ := d.Notifications(ctx, 5)
	if len(got) != 1 || got[0].ID != id || got[0].Key != "k" || got[0].OriginID != "" || got[0].Retries != 0 || !got[0].NextRetry.IsZero() {
		t.Errorf("the log survives: %+v", got)
	}
	if _, err := d.RecordNotify(ctx, NotifyMessage{Created: ts(5), Source: "h", Severity: "info", Route: "r", Body: "b", Status: NotifyQueued, OriginID: "o-1234567", NextRetry: ts(9), Expires: ts(99)}); err != nil {
		t.Errorf("the outbox columns exist: %v", err)
	}
}

func TestFindOriginReturnsTheNewestMessageWithThatId(t *testing.T) {
	d, _ := open(t)
	a := msg(1, "warn", "", NotifyFailed, 100)
	a.OriginID = "h1-aaaaaaaa"
	b := msg(2, "warn", "", NotifyDelivered, 200)
	b.OriginID = "h1-aaaaaaaa"
	o := msg(3, "warn", "", NotifyDelivered, 300)
	o.OriginID = "h2-bbbbbbbb"
	for _, m := range []NotifyMessage{a, b, o, msg(4, "warn", "", NotifyDelivered, 400)} {
		d.RecordNotify(ctx, m)
	}
	got, found, err := d.FindOrigin(ctx, "h1-aaaaaaaa")
	if err != nil || !found || got.Status != NotifyDelivered || !got.Created.Equal(ts(200)) || got.OriginID != "h1-aaaaaaaa" {
		t.Errorf("%+v %v %v", got, found, err)
	}
	if _, found, _ := d.FindOrigin(ctx, "nope"); found {
		t.Error("an id nobody has")
	}
	if _, found, _ := d.FindOrigin(ctx, ""); found {
		t.Error("no id never matches the messages that have none")
	}
}

func TestTheOutboxQueueAndItsUpdates(t *testing.T) {
	d, _ := open(t)
	q := func(created, next int64, key string) NotifyMessage {
		m := msg(1, "warn", key, NotifyQueued, created)
		m.NextRetry, m.Expires, m.LastError = ts(next), ts(created+1000), "down"
		return m
	}
	ida, _ := d.RecordNotify(ctx, q(100, 110, "a"))
	idb, _ := d.RecordNotify(ctx, q(90, 500, "b")) // not due yet
	idc, _ := d.RecordNotify(ctx, q(95, 100, "c"))
	d.RecordNotify(ctx, msg(1, "warn", "d", NotifyDelivered, 50))
	due, err := d.DueOutbox(ctx, ts(200), 10)
	if err != nil || len(due) != 2 || due[0].ID != idc || due[1].ID != ida {
		t.Fatalf("due, oldest first, queued only: %+v %v", due, err)
	}
	if one, _ := d.DueOutbox(ctx, ts(200), 1); len(one) != 1 || one[0].ID != idc {
		t.Errorf("limit: %+v", one)
	}
	if due[0].Retries != 0 || due[0].LastError != "down" || !due[0].Expires.Equal(ts(1095)) || !due[0].NextRetry.Equal(ts(100)) {
		t.Errorf("%+v", due[0])
	}
	// a retry that fails: still queued, later, with the attempt
	ok, err := d.UpdateOutbox(ctx, ida, NotifyQueued, ts(300), 1, "still down", []NotifyAttempt{{At: ts(200), Notifier: "n", Endpoint: "e", Error: "refused"}})
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	// delivered: no longer queued
	if ok, _ := d.UpdateOutbox(ctx, idc, NotifyDelivered, time.Time{}, 3, "", nil); !ok {
		t.Fatal("delivered")
	}
	// a message that is no longer queued is left alone, so a delivery by another process is not undone
	if ok, _ := d.UpdateOutbox(ctx, idc, NotifyQueued, ts(999), 9, "undo", nil); ok {
		t.Error("a delivered message must not be queued again")
	}
	got, _ := d.Notifications(ctx, 10)
	by := map[int64]NotifyMessage{}
	for _, m := range got {
		by[m.ID] = m
	}
	if a := by[ida]; a.Status != NotifyQueued || a.Retries != 1 || a.LastError != "still down" || !a.NextRetry.Equal(ts(300)) || len(a.Attempts) != 1 {
		t.Errorf("%+v", a)
	}
	if c := by[idc]; c.Status != NotifyDelivered || c.Retries != 3 || c.LastError != "" || !c.NextRetry.IsZero() {
		t.Errorf("%+v", c)
	}
	_ = idb
}

func TestStaleOutboxAndExpiredCounts(t *testing.T) {
	d, _ := open(t)
	if st, err := d.StaleOutbox(ctx, ts(1000)); err != nil || st.Count != 0 {
		t.Fatalf("empty: %+v %v", st, err)
	}
	a, b, c := msg(1, "warn", "a", NotifyQueued, 100), msg(2, "warn", "b", NotifyQueued, 200), msg(3, "warn", "c", NotifyQueued, 900)
	a.Retries, a.LastError = 3, "oldest error"
	b.Retries, b.LastError = 7, "newer error"
	for _, m := range []NotifyMessage{a, b, c} {
		d.RecordNotify(ctx, m)
	}
	st, err := d.StaleOutbox(ctx, ts(500))
	if err != nil || st.Count != 2 || !st.Oldest.Equal(ts(100)) || st.MaxRetries != 7 || st.LastError != "oldest error" {
		t.Errorf("only those created at or before the cutoff: %+v %v", st, err)
	}
	e1, e2 := msg(4, "warn", "x", NotifyExpired, 100), msg(5, "warn", "y", NotifyExpired, 100)
	e1.Expires, e2.Expires = ts(300), ts(800)
	d.RecordNotify(ctx, e1)
	d.RecordNotify(ctx, e2)
	if n, _ := d.CountExpiredSince(ctx, ts(500)); n != 1 {
		t.Errorf("by when they expired: %d", n)
	}
	if n, _ := d.CountExpiredSince(ctx, ts(0)); n != 2 {
		t.Errorf("%d", n)
	}
}

func TestActionNoncesAreUsedOnceAndForgottenWhenTheyExpire(t *testing.T) {
	d, _ := open(t)
	used, err := d.ConsumeActionNonce(ctx, "n1", "op", ts(100), ts(200))
	if err != nil || used {
		t.Fatalf("first use: %v %v", used, err)
	}
	if used, _ := d.ConsumeActionNonce(ctx, "n1", "op", ts(110), ts(200)); !used {
		t.Error("second use")
	}
	if used, _ := d.ConsumeActionNonce(ctx, "n2", "op", ts(110), ts(300)); used {
		t.Error("another nonce")
	}
	// once a nonce has expired it is forgotten (a token that late is refused before this is asked)
	if used, _ := d.ConsumeActionNonce(ctx, "n3", "op", ts(250), ts(400)); used {
		t.Fatal("n3")
	}
	var n int
	d.db.QueryRow(`SELECT COUNT(*) FROM action_nonces`).Scan(&n)
	if n != 2 {
		t.Errorf("n1 (expired at 200) was forgotten, n2 and n3 kept: %d", n)
	}
}

func TestAMessagesActionsRoundTrip(t *testing.T) {
	d, _ := open(t)
	m := msg(1, "warn", "", NotifyQueued, 100)
	m.ActionsJSON = `[{"label":"Take over","op":"failover.takeover"}]`
	m.NextRetry = ts(105)
	id, _ := d.RecordNotify(ctx, m)
	due, _ := d.DueOutbox(ctx, ts(200), 5)
	if len(due) != 1 || due[0].ID != id || due[0].ActionsJSON != m.ActionsJSON {
		t.Errorf("%+v", due)
	}
	d.RecordNotify(ctx, msg(2, "warn", "", NotifyDelivered, 300))
	if got, _ := d.Notifications(ctx, 5); got[0].ActionsJSON != "[]" {
		t.Errorf("none is []: %q", got[0].ActionsJSON)
	}
}
