// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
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

// wait waits until no phase runs, at most d, and lets none begin after it: false when one still runs.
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
		return false
	}
}
