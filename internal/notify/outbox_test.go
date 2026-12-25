// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func (r *rig) queued() []state.NotifyMessage {
	r.t.Helper()
	q, err := r.db.DueOutbox(context.Background(), r.now.Add(1000*time.Hour), 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	return q
}

func (r *rig) drain() int {
	r.t.Helper()
	n, err := r.e.Drain(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) row(id int64) state.NotifyMessage {
	r.t.Helper()
	all, _ := r.db.Notifications(context.Background(), 1000)
	for _, m := range all {
		if m.ID == id {
			return m
		}
	}
	r.t.Fatalf("no message %d", id)
	return state.NotifyMessage{}
}

func queuedRig(t *testing.T) (*rig, Receipt) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, nil)
	r.sink.Fail("*", errors.New("network is unreachable"))
	rc := r.send(Message{Severity: "warn", Key: "k", Title: "disk", Body: "almost full", Tags: []string{"warning"}})
	if rc.Status != state.NotifyQueued {
		t.Fatalf("%+v", rc)
	}
	return r, rc
}

func TestAMessageNoNotifierTookIsKeptAndRetriedWithBackoffUntilItIsDelivered(t *testing.T) {
	r, rc := queuedRig(t)
	row := r.row(rc.ID)
	if row.Status != state.NotifyQueued || !row.NextRetry.Equal(t0.Add(5*time.Second)) || !row.Expires.Equal(t0.Add(24*time.Hour)) || row.OriginID == "" || row.LastError == "" {
		t.Fatalf("queued: %+v", row)
	}
	// not due yet
	if n := r.drain(); n != 0 || len(r.sink.Deliveries()) != 0 {
		t.Fatal("nothing is tried before its time")
	}
	// due, still down: waits longer each time, up to the cap
	var waits []time.Duration
	for i := 0; i < 8; i++ {
		r.now = r.row(rc.ID).NextRetry
		r.drain()
		got := r.row(rc.ID)
		if got.Status != state.NotifyQueued || got.Retries != i+1 {
			t.Fatalf("retry %d: %+v", i+1, got)
		}
		waits = append(waits, got.NextRetry.Sub(r.now))
	}
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i := range want {
		if waits[i] != want[i] {
			t.Errorf("wait %d: %v, want %v", i+1, waits[i], want[i])
		}
	}
	// the network comes back: the next drain delivers it, once, with what it was sent with
	r.sink.Fail("*", nil)
	r.now = r.row(rc.ID).NextRetry
	if n := r.drain(); n != 1 {
		t.Fatalf("delivered %d", n)
	}
	d := r.sink.Deliveries()
	if len(d) != 1 || d[0].Message.Title != "disk" || d[0].Message.Body != "almost full" || d[0].Message.Severity != "warn" || d[0].Message.Tags[0] != "warning" || d[0].Message.Source != "h1" || d[0].Message.ID != row.OriginID {
		t.Errorf("%+v", d)
	}
	if got := r.row(rc.ID); got.Status != state.NotifyDelivered || got.Retries != 9 || len(got.Attempts) != 10 || !got.NextRetry.IsZero() {
		t.Errorf("%+v", got)
	}
	if n := r.drain(); n != 0 || len(r.sink.Deliveries()) != 1 {
		t.Error("a delivered message is not sent again")
	}
}

func TestAMessageThatOutlivesItsExpiryIsDroppedAndCounted(t *testing.T) {
	r, rc := queuedRig(t)
	r.now = t0.Add(24*time.Hour + time.Second)
	if n := r.drain(); n != 0 || len(r.sink.Deliveries()) != 0 {
		t.Fatal("an expired message is not sent")
	}
	if got := r.row(rc.ID); got.Status != state.NotifyExpired || !got.NextRetry.IsZero() {
		t.Errorf("%+v", got)
	}
	if p := r.e.Problems(context.Background()); len(p) != 1 || !strings.Contains(p[0], "1 notification(s) expired undelivered in the last 24 h") {
		t.Errorf("a lost alert is something to know about: %v", p)
	}
	r.now = r.now.Add(25 * time.Hour)
	if p := r.e.Problems(context.Background()); len(p) != 0 {
		t.Errorf("it stops being reported after a day: %v", p)
	}
	r.sink.Fail("*", nil)
	if r.drain() != 0 || len(r.sink.Deliveries()) != 0 {
		t.Error("an expired message never comes back")
	}
}

func TestExpiryFollowsTheManifest(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, &manifest.Notifications{Outbox: &manifest.NotifyOutbox{AlertAfter: "10m", ExpireAfter: "30m"}})
	if r.e.AlertAfter != 10*time.Minute || r.e.ExpireAfter != 30*time.Minute {
		t.Errorf("%v %v", r.e.AlertAfter, r.e.ExpireAfter)
	}
	r.sink.Fail("*", errors.New("down"))
	rc := r.send(Message{Body: "short-lived"})
	if got := r.row(rc.ID); !got.Expires.Equal(t0.Add(30 * time.Minute)) {
		t.Errorf("expires %v, want %v", got.Expires, t0.Add(30*time.Minute))
	}
}

func TestProblemsSpeakOnlyOnceAMessageHasWaitedTooLong(t *testing.T) {
	r, _ := queuedRig(t)
	if p := r.e.Problems(context.Background()); len(p) != 0 {
		t.Errorf("a message that has just been queued is not a problem: %v", p)
	}
	r.now = t0.Add(59 * time.Minute)
	if p := r.e.Problems(context.Background()); len(p) != 0 {
		t.Errorf("%v", p)
	}
	r.now = t0.Add(61 * time.Minute)
	r.drain()
	p := r.e.Problems(context.Background())
	if len(p) != 1 || !strings.Contains(p[0], "1 notification(s) undelivered for over 60 min") || !strings.Contains(p[0], "since 2026-10-18 12:00 UTC") || !strings.Contains(p[0], "network is unreachable") {
		t.Errorf("%v", p)
	}
	r.sink.Fail("*", nil)
	r.now = r.now.Add(10 * time.Minute)
	r.drain()
	if p := r.e.Problems(context.Background()); len(p) != 0 {
		t.Errorf("delivered: %v", p)
	}
	var nilEngine *Engine
	if nilEngine.Problems(context.Background()) != nil {
		t.Error("no engine, no problems")
	}
}

func TestAQueuedMessageWhoseRouteWasRemovedWaitsAndSaysSo(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"maintenance": {Notifiers: manifest.Steps("n")}}})
	r.e.Relay = false
	r.sink.Fail("*", errors.New("down"))
	rc := r.send(Message{Route: "maintenance", Body: "x"})
	delete(r.e.policy.Routes, "maintenance")
	r.e.policy.Routes["other"] = manifest.NotifyRoute{Notifiers: manifest.Steps("n")}
	r.now = r.now.Add(time.Minute)
	r.drain()
	got := r.row(rc.ID)
	if got.Status != state.NotifyQueued || got.Retries != 1 || !strings.Contains(got.LastError, `unknown route "maintenance"`) || !got.NextRetry.After(r.now) {
		t.Errorf("it waits, with the reason, instead of being retried at once forever: %+v", got)
	}
}

func TestDrainTakesABatchAtATimeOldestFirst(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, nil)
	r.e.Relay = false
	r.sink.Fail("*", errors.New("down"))
	for i := 0; i < 25; i++ {
		r.now = r.now.Add(time.Second)
		r.send(Message{Title: string(rune('a' + i)), Body: "x"})
	}
	r.sink.Fail("*", nil)
	r.now = r.now.Add(time.Minute)
	if n := r.drain(); n != drainBatch {
		t.Fatalf("one drain delivers a batch: %d", n)
	}
	if first := r.sink.Deliveries()[0].Message.Title; first != "a" {
		t.Errorf("oldest first: %q", first)
	}
	if n := r.drain(); n != 5 || len(r.sink.Deliveries()) != 25 {
		t.Errorf("the rest: %d", n)
	}
}

func TestTwoDrainsAtOnceSendAMessageOnce(t *testing.T) {
	r, _ := queuedRig(t)
	r.sink.Fail("*", nil)
	r.now = r.now.Add(time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.e.Drain(context.Background()) }()
	}
	wg.Wait()
	if n := len(r.sink.Deliveries()); n != 1 {
		t.Errorf("sent %d times", n)
	}
}

func TestPruneNeverTakesAQueuedMessage(t *testing.T) {
	r, rc := queuedRig(t)
	r.now = t0.Add(HistoryAge + time.Hour)
	r.e.ExpireAfter = 1000 * time.Hour
	r.send(Message{Body: "later"})
	if got := r.row(rc.ID); got.Status != state.NotifyQueued {
		t.Errorf("an undelivered message outlives the history age: %+v", got)
	}
}

func TestMessagesGetAnIdAndARepeatIsRecognised(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, nil)
	a, b := r.send(Message{Body: "x"}), r.send(Message{Body: "x"})
	ida, idb := r.sink.Deliveries()[0].Message.ID, r.sink.Deliveries()[1].Message.ID
	if !strings.HasPrefix(ida, "h1-") || len(ida) < 30 || ida == idb || a.Duplicate || b.Duplicate {
		t.Errorf("ids %q %q", ida, idb)
	}
	// the same id again (a relay that timed out and came back, a retry): answered, not sent
	dup := r.send(Message{Body: "x", ID: "peer-abc123456789"})
	again := r.send(Message{Body: "x", ID: "peer-abc123456789"})
	if dup.Duplicate || !again.Duplicate || again.Status != state.NotifyDelivered || again.ID != dup.ID || len(r.sink.Deliveries()) != 3 {
		t.Errorf("%+v %+v (%d sent)", dup, again, len(r.sink.Deliveries()))
	}
	// an id whose message failed is tried again
	r.sink.Fail("*", errors.New("down"))
	r.e.Relay = false
	failed := r.send(Message{Body: "y", ID: "peer-failed12345", Relay: true})
	r.sink.Fail("*", nil)
	retry := r.send(Message{Body: "y", ID: "peer-failed12345", Relay: true})
	if failed.Status != state.NotifyFailed || retry.Status != state.NotifyDelivered || retry.Duplicate {
		t.Errorf("%+v %+v", failed, retry)
	}
}

// A queued message keeps its link and its end, in the row the schema already has, and is dropped when it ends.
func TestAQueuedMessageKeepsItsLinkAndEndsAtItsUntil(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, nil)
	r.e.Relay = false
	r.sink.Fail("*", errors.New("down"))
	until := t0.Add(10 * time.Minute)
	m := Message{Title: "t", Body: "b", Link: "https://h.example.org/r/1", LinkLabel: "Open it", Until: until}
	first, second := r.send(m), r.send(Message{Body: "only an end", Until: until})
	plain, event := r.send(Message{Body: "neither"}), r.send(Message{Body: "x", Event: "failover.status", Data: map[string]string{"state": "ok"}, Until: until})
	if got := r.row(first.ID); got.Status != state.NotifyQueued || !got.Expires.Equal(until) {
		t.Errorf("it expires at its end: %+v", got)
	}
	if got := r.row(plain.ID); !got.Expires.Equal(t0.Add(24*time.Hour)) || r.queued()[2].EventJSON != "" {
		t.Errorf("one without either is kept as before: %+v", got)
	}
	r.sink.Fail("*", nil)
	r.now = t0.Add(time.Minute)
	if n := r.drain(); n != 4 {
		t.Fatalf("delivered %d", n)
	}
	d := r.sink.Deliveries()
	if got := d[0].Message; got.Link != m.Link || got.LinkLabel != m.LinkLabel || !got.Until.Equal(until) || got.Event != "" {
		t.Errorf("%+v", got)
	}
	if got := d[1].Message; got.Link != "" || !got.Until.Equal(until) {
		t.Errorf("%+v", got)
	}
	if got := d[3].Message; got.Event != "failover.status" || got.Data["state"] != "ok" || !got.Until.Equal(until) || r.row(event.ID).Status != state.NotifyDelivered || r.row(second.ID).Status != state.NotifyDelivered {
		t.Errorf("%+v", got)
	}

	r.sink.Fail("*", errors.New("down"))
	late := r.send(m)
	r.sink.Fail("*", nil)
	r.now = until
	if n := r.drain(); n != 0 || len(r.sink.Deliveries()) != 4 {
		t.Error("a message past its end is not sent")
	}
	if got := r.row(late.ID); got.Status != state.NotifyExpired {
		t.Errorf("%+v", got)
	}
}

// One drain can take minutes, a slow try after another, so a message is looked at with the time it is by then.
func TestAMessageThatEndsWhileOthersAreTriedIsNotSent(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, nil)
	r.e.Relay = false
	r.sink.Fail("*", errors.New("down"))
	until := t0.Add(time.Minute)
	first, second := r.send(Message{Body: "first"}), r.send(Message{Body: "second", Until: until})
	slow := &slowNotifier{r: r, takes: 30 * time.Second}
	r.e.Adapters["n"] = slow
	r.now = until.Add(-10 * time.Second)
	if n := r.drain(); n != 1 || len(slow.took) != 1 || slow.took[0] != "first" {
		t.Errorf("delivered %d: %v", n, slow.took)
	}
	if a, b := r.row(first.ID), r.row(second.ID); a.Status != state.NotifyDelivered || b.Status != state.NotifyExpired {
		t.Errorf("%s, %s", a.Status, b.Status)
	}
}

// slowNotifier takes every message, and moves the rig's clock on by what that took.
type slowNotifier struct {
	r     *rig
	takes time.Duration
	took  []string
}

func (s *slowNotifier) Send(_ context.Context, _, _ string, m Message) error {
	s.r.now = s.r.now.Add(s.takes)
	s.took = append(s.took, m.Body)
	return nil
}
