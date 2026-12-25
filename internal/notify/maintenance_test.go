// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// inWindow makes the rig's host be in a maintenance window that ends an hour after t0 (and not before it starts: the rig's clock decides).
func inWindow(r *rig, reason string) {
	r.e.Maintenance = func(now time.Time) maintenance.State {
		until := t0.Add(time.Hour)
		if !now.Before(until) {
			return maintenance.State{Expired: true, Until: until, Reason: reason}
		}
		return maintenance.State{Active: true, Until: until, Started: t0, Reason: reason}
	}
}

func TestMaintenanceHoldsBelowCritical(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	inWindow(r, "docker restart")
	for _, sev := range []string{"info", "notice", "warn"} {
		rc := r.send(Message{Body: "x " + sev, Severity: sev, Key: "k-" + sev})
		if rc.Status != state.NotifyHeld || rc.ID == 0 || !strings.Contains(rc.Error, "maintenance until 13:00 UTC: docker restart") {
			t.Errorf("%s: %+v", sev, rc)
		}
	}
	if n := len(r.sink.Deliveries()); n != 0 {
		t.Fatalf("%d messages were sent in a window", n)
	}
	held, err := r.db.HeldSince(context.Background(), t0)
	if err != nil || len(held) != 3 || held[0].Body != "x info" || held[2].Body != "x warn" {
		t.Fatalf("held %v, %v", held, err)
	}
}

func TestMaintenanceLetsCriticalThrough(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	inWindow(r, "x")
	rc := r.send(Message{Body: "disk full", Severity: "critical"})
	if rc.Status != state.NotifyDelivered || len(r.sink.Deliveries()) != 1 {
		t.Fatalf("%+v", rc)
	}
}

func TestMaintenanceLetsRelayedAndActionMessagesThrough(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	inWindow(r, "x")
	rc := r.send(Message{Body: "from another host", Severity: "warn", Relay: true, ID: "0123456789abcdef0123456789abcdef"})
	if rc.Status != state.NotifyDelivered {
		t.Fatalf("a relayed message is another host's to send: %+v", rc)
	}
	// a message with actions is a question for the owner; it needs the action machinery to send, so the rule is checked where it is made
	if _, held := r.e.heldByMaintenance(Message{Actions: []Action{{Label: "Allow"}}}, manifest.Severity{Name: "warn"}, t0); held {
		t.Fatal("a message with actions must not be held")
	}
	// so is one with a link: a deploy waits minutes for its approval
	if rc := r.send(Message{Body: "approve? https://hermes.example.org/r/1", Severity: "warn", Link: "https://hermes.example.org/r/1"}); rc.Status != state.NotifyDelivered {
		t.Fatalf("a message with a link must not be held: %+v", rc)
	}
}

func TestMaintenanceEndsByItself(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	inWindow(r, "x")
	if rc := r.send(Message{Body: "during", Severity: "warn", Key: "same"}); rc.Status != state.NotifyHeld {
		t.Fatalf("%+v", rc)
	}
	r.now = t0.Add(time.Hour) // the window's end is outside it
	rc := r.send(Message{Body: "after", Severity: "warn", Key: "same"})
	// the held message did not use up the dedupe window: the same key, once the window is over, is sent
	if rc.Status != state.NotifyDelivered || rc.SuppressedBy != 0 {
		t.Fatalf("after the window: %+v", rc)
	}
}

func TestNoMaintenanceHookOrAClosedWindowSendsAsBefore(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	if rc := r.send(Message{Body: "a", Severity: "warn"}); rc.Status != state.NotifyDelivered {
		t.Fatalf("no hook: %+v", rc)
	}
	r.e.Maintenance = func(time.Time) maintenance.State { return maintenance.State{} }
	if rc := r.send(Message{Body: "b", Severity: "warn"}); rc.Status != state.NotifyDelivered {
		t.Fatalf("closed window: %+v", rc)
	}
}

func TestHeldMessageIsNotQueuedForRetry(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	inWindow(r, "x")
	r.send(Message{Body: "x", Severity: "warn"})
	r.now = t0.Add(3 * time.Hour)
	due, err := r.db.DueOutbox(context.Background(), r.now, 10)
	if err != nil || len(due) != 0 {
		t.Fatalf("a held message is gone for good, not retried: %v, %v", due, err)
	}
}

// How a deploy ended is what the owner is waiting for, during a window too.
func TestMaintenanceLetsNoHoldThrough(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	inWindow(r, "x")
	if rc := r.send(Message{Body: "the deploy is done", Severity: "notice", NoHold: true}); rc.Status != state.NotifyDelivered || len(r.sink.Deliveries()) != 1 {
		t.Fatalf("%+v", rc)
	}
}
