// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"log"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// View is one scan together with the findings computed from it.
type View struct {
	Snapshot *Snapshot `json:"snapshot"`
	Drift    []Drift   `json:"drift"`
}

// Watcher keeps the latest View fresh: it rescans on an interval and whenever Docker reports a container event (debounced), and
// tells subscribers after each scan. Reads are served from memory, never from a fresh scan.
type Watcher struct {
	Scan     func(ctx context.Context) (*Snapshot, error)
	Manifest *manifest.Manifest
	Self     string
	Interval time.Duration // between scans (default 15s)
	Debounce time.Duration // quiet time after an event before rescanning (default 2s)
	Events   func(ctx context.Context, onEvent func()) error
	// ExtraDrift adds findings that do not come from a scan (the icon checks); it is called after every scan and must not block.
	ExtraDrift func() []Drift

	mu          sync.RWMutex
	latest      *View
	lastAttempt time.Time // the last time a scan was tried: the loop's clock, so a stalled loop is visible
	lastOK      time.Time
	lastErr     error
	subs        map[chan struct{}]struct{}
	kick        chan struct{}
}

// Latest returns the most recent view, or nil before the first scan.
func (w *Watcher) Latest() *View {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.latest
}

// ScanStatus says when a scan was last tried, when one last succeeded, and why the last one failed (nil if it did not).
func (w *Watcher) ScanStatus() (attempt, ok time.Time, err error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.lastAttempt, w.lastOK, w.lastErr
}

// Subscribe returns a channel that receives a value after each scan (never blocks the watcher), and a function that ends the subscription.
func (w *Watcher) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	w.mu.Lock()
	if w.subs == nil {
		w.subs = map[chan struct{}]struct{}{}
	}
	w.subs[ch] = struct{}{}
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		delete(w.subs, ch)
		w.mu.Unlock()
	}
}

// Refresh scans now and publishes the result. A failed scan keeps the previous view.
func (w *Watcher) Refresh(ctx context.Context) error {
	snap, err := w.Scan(ctx)
	if err != nil {
		w.mu.Lock()
		w.lastAttempt, w.lastErr = time.Now(), err
		w.mu.Unlock()
		return err
	}
	v := &View{Snapshot: snap, Drift: Drifts(snap, w.Manifest, w.Self)}
	if w.ExtraDrift != nil {
		v.Drift = append(v.Drift, w.ExtraDrift()...)
	}
	if v.Drift == nil {
		v.Drift = []Drift{}
	}
	w.mu.Lock()
	w.latest = v
	w.lastAttempt, w.lastOK, w.lastErr = time.Now(), time.Now(), nil
	for ch := range w.subs {
		select {
		case ch <- struct{}{}:
		default: // a subscriber that has not read the last notice does not need another
		}
	}
	w.mu.Unlock()
	return nil
}

// Run scans until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	if w.Interval <= 0 {
		w.Interval = 15 * time.Second
	}
	if w.Debounce <= 0 {
		w.Debounce = 2 * time.Second
	}
	w.kick = make(chan struct{}, 1)
	if w.Events != nil {
		go w.followEvents(ctx)
	}
	scan := func() {
		if err := w.Refresh(ctx); err != nil && ctx.Err() == nil {
			log.Printf("catalog: scan failed, keeping the previous view: %v", err)
		}
	}
	scan()
	tick := time.NewTicker(w.Interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			scan()
		case <-w.kick:
			// Wait for the burst of events (a compose up fires many) to settle, then scan once.
			t := time.NewTimer(w.Debounce)
		settle:
			for {
				select {
				case <-w.kick:
					t.Reset(w.Debounce)
				case <-t.C:
					break settle
				case <-ctx.Done():
					return
				}
			}
			scan()
		}
	}
}

// followEvents turns Docker events into kicks, reconnecting with a growing pause if the stream breaks.
func (w *Watcher) followEvents(ctx context.Context) {
	pause := time.Second
	for ctx.Err() == nil {
		err := w.Events(ctx, func() {
			select {
			case w.kick <- struct{}{}:
			default:
			}
		})
		if ctx.Err() != nil {
			return
		}
		log.Printf("catalog: %v; reconnecting in %s", err, pause)
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		if pause < 30*time.Second {
			pause *= 2
		}
	}
}
