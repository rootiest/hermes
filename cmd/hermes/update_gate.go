// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"log"
	"sync"
	"time"
)

// phaseGate counts the phases of pair updates that run in the daemon for other hosts, so that a stopping Hermes waits for the one in progress and
// starts no other. The zero value is open.
type phaseGate struct {
	mu               sync.Mutex
	n                int
	stopping, closed bool
	idle             chan struct{} // closed by the last phase to leave while wait asks
}

// enter lets a phase begin. While Hermes stops only one that takes a copy back may (back), until wait has returned.
func (g *phaseGate) enter(back bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || (g.stopping && !back) {
		return false
	}
	g.n++
	return true
}

func (g *phaseGate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n--; g.n == 0 && g.idle != nil {
		g.closed = true
		close(g.idle)
		g.idle = nil
	}
}

// stop says that Hermes is stopping.
func (g *phaseGate) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopping = true
}

func (g *phaseGate) isStopping() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopping
}

// wait waits until no phase runs, at most d, and lets none begin after it, a copy's rollback neither: false when one still runs.
func (g *phaseGate) wait(d time.Duration) bool {
	g.mu.Lock()
	g.stopping = true
	if g.n == 0 {
		g.closed = true
		g.mu.Unlock()
		return true
	}
	idle := make(chan struct{})
	g.idle = idle
	g.mu.Unlock()
	select {
	case <-idle:
		return true
	case <-time.After(d):
		g.mu.Lock()
		defer g.mu.Unlock()
		g.closed, g.idle = true, nil
		return false
	}
}

// endPlans has a stopping Hermes wait for the plans in progress, which all have their time from the moment it is asked to stop: the updates (the task's,
// the one carried on after the start, the part of a pair's) until the given time, a promotion or a failback for liveGrace. An undo that has begun is
// always waited for. A plan that does not end in time is left as a crash leaves it: its record says how far it came, forwards or in its undo, and the
// next start carries it on.
func endPlans(until time.Time, gate *phaseGate, tasks func(), resumed func(until time.Time), live func()) {
	gate.stop()
	tasks()
	resumed(until)
	if !gate.wait(time.Until(until)) {
		log.Printf("update: the part of a pair's update in progress did not end within %v; the next start carries it on", updateGrace)
	}
	live()
}
