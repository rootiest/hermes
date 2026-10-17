// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatcherRefreshPublishesAndKeepsViewOnFailure(t *testing.T) {
	fail := false
	w := &Watcher{Scan: func(context.Context) (*Snapshot, error) {
		if fail {
			return nil, errors.New("docker is down")
		}
		return &Snapshot{Host: HostFacts{Hostname: "h"}}, nil
	}}
	if w.Latest() != nil {
		t.Fatal("no view before the first scan")
	}
	ch, cancel := w.Subscribe()
	defer cancel()
	if err := w.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	default:
		t.Fatal("subscriber was not notified")
	}
	first := w.Latest()
	if first == nil || first.Snapshot.Host.Hostname != "h" || first.Drift == nil {
		t.Fatalf("view: %+v", first)
	}
	fail = true
	if err := w.Refresh(context.Background()); err == nil {
		t.Fatal("a failed scan must report the error")
	}
	if w.Latest() != first {
		t.Error("a failed scan must keep the previous view")
	}
}

func TestWatcherRunScansOnEventsAfterDebounce(t *testing.T) {
	var scans atomic.Int32
	w := &Watcher{
		Scan:     func(context.Context) (*Snapshot, error) { scans.Add(1); return &Snapshot{}, nil },
		Interval: time.Hour, // only events (and the first scan) trigger
		Debounce: 30 * time.Millisecond,
		Events: func(ctx context.Context, onEvent func()) error {
			for i := 0; i < 5; i++ { // a burst, as a compose up produces
				onEvent()
			}
			<-ctx.Done()
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()

	deadline := time.Now().Add(3 * time.Second)
	for scans.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond) // let any extra scan show up
	if got := scans.Load(); got != 2 {
		t.Errorf("scans = %d, want 2 (the first, then one for the whole burst)", got)
	}
	cancel()
	<-done
}

func TestWatcherAddsExtraDriftAfterEveryScan(t *testing.T) {
	extra := []Drift{{Severity: Warn, Code: "icon-stale", Service: "vault", Message: "m"}}
	w := &Watcher{Scan: func(context.Context) (*Snapshot, error) { return &Snapshot{Host: HostFacts{Hostname: "h"}}, nil }}
	w.Refresh(context.Background())
	if n := len(w.Latest().Drift); n != 0 {
		t.Fatalf("no extra drift without a source: %d", n)
	}
	w.ExtraDrift = func() []Drift { return extra }
	w.Refresh(context.Background())
	got := w.Latest().Drift
	if len(got) != 1 || got[0].Code != "icon-stale" || got[0].Service != "vault" {
		t.Errorf("extra drift: %+v", got)
	}
	extra = nil // the finding clears with the next scan
	w.Refresh(context.Background())
	if n := len(w.Latest().Drift); n != 0 {
		t.Errorf("cleared: %d", n)
	}
}
