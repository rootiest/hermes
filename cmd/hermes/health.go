// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// networkProblemDelay is how long a network or transient error must last before /problems shows it, so short API blips that recover by themselves do not page.
const networkProblemDelay = 10 * time.Minute

type healthEntry struct {
	id    string
	verb  string
	err   string
	since time.Time
	delay time.Duration
}

// daemonHealth tracks failures in the daemon's background loops (DNS live, notifications, live failover) so /problems surfaces them instead of the journal alone.
// It never sends notifications itself, so a failing notifier cannot report itself in a loop.
type daemonHealth struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]healthEntry
}

func newDaemonHealth() *daemonHealth {
	return &daemonHealth{now: time.Now, entries: map[string]healthEntry{}}
}

func (h *daemonHealth) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func cleanProblemText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// Set records an active failure under key, or clears it when err is nil. id must be "<kind> <name>" (two space-separated words) so the status page keeps a
// stable identity across error text and elapsed time changes; delay is 0 for configuration errors shown at once, or networkProblemDelay for network errors.
func (h *daemonHealth) Set(key, id, verb string, err error, delay time.Duration) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = map[string]healthEntry{}
	}
	if err == nil {
		delete(h.entries, key)
		return
	}
	now := h.clock()
	e, ok := h.entries[key]
	if !ok {
		e.since = now
		e.delay = delay
	} else if delay < e.delay {
		e.delay = delay
	}
	e.id = cleanProblemText(id)
	e.verb = cleanProblemText(verb)
	e.err = cleanProblemText(err.Error())
	h.entries[key] = e
}

// Problems returns the active problems whose delay has elapsed, sorted.
func (h *daemonHealth) Problems(context.Context) []string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock()
	var out []string
	for _, e := range h.entries {
		if e.delay > 0 && now.Sub(e.since) < e.delay {
			continue
		}
		line := e.id + " " + e.verb
		if e.delay > 0 {
			line += " for " + healthAgo(now.Sub(e.since))
		}
		if e.err != "" {
			line += ": " + e.err
		}
		out = append(out, line)
	}
	sort.Strings(out)
	return out
}

func healthAgo(d time.Duration) string {
	switch {
	case d < 90*time.Minute:
		return fmt.Sprintf("%d min", int(d.Round(time.Minute).Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Round(time.Hour).Hours()))
	}
	return fmt.Sprintf("%d d", int(d.Hours())/24)
}
