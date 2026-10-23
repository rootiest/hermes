// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package edgelive decides where a live target points (docs/flip.md, step 2): the first healthy of its hosts, in the manifest's order. What is
// behind a live target runs on every one of its hosts, so moving it moves no data and no one is asked. The decision is pure: the daemon and
// `hermes dns live` call the same Decide with what they see.
package edgelive

import (
	"fmt"
	"time"
)

// FailAfter is how long the host a target points at must have failed before the target leaves it; HealAfter how long a more preferred host must
// have been healthy before the target comes back to it.
const (
	FailAfter = 2 * time.Minute
	HealAfter = 10 * time.Minute
)

// Facts are what the decider sees now.
type Facts struct {
	Now time.Time
	// Up says, for each host, whether its edge serves: the decider's own fetch or any witness's. A host that is missing is not known this time.
	Up map[string]bool
	// At is the host the target points at now ("" when its record names none of the hosts, or there is none).
	At string
}

// Edge is what is remembered of one host between looks.
type Edge struct {
	UpSince   time.Time `json:"up_since,omitzero"`
	DownSince time.Time `json:"down_since,omitzero"`
}

// State is what is remembered between looks (and kept over a restart).
type State struct {
	Edges map[string]Edge `json:"edges"`
}

// Decide is where the target should point (to: "" leaves it), and why. hosts are the target's hosts in order of preference.
//   - It points at none of them: the first that is up.
//   - The one it points at has been down for FailAfter: the first other that is up.
//   - A host before it has been up for HealAfter: that host.
//
// It never moves to a host that is not up now, so a decider that sees every edge down (cut off itself) leaves the target where it is.
func Decide(st State, f Facts, hosts []string) (State, string, string) {
	next := State{Edges: map[string]Edge{}}
	for _, h := range hosts {
		e := st.Edges[h]
		up, known := f.Up[h]
		switch {
		case !known:
		case up:
			if e.UpSince.IsZero() {
				e.UpSince = f.Now
			}
			e.DownSince = time.Time{}
		default:
			if e.DownSince.IsZero() {
				e.DownSince = f.Now
			}
			e.UpSince = time.Time{}
		}
		next.Edges[h] = e
	}
	upNow := func(h string) bool { return f.Up[h] } // seen up in this look, not only before
	firstUp := func(except string) string {
		for _, h := range hosts {
			if h != except && upNow(h) {
				return h
			}
		}
		return ""
	}
	at := -1
	for i, h := range hosts {
		if h == f.At {
			at = i
		}
	}
	if at < 0 {
		if to := firstUp(""); to != "" {
			return next, to, fmt.Sprintf("it points at none of %v; %s is up", hosts, to)
		}
		return next, "", fmt.Sprintf("it points at none of %v, and none is up", hosts)
	}
	if d := next.Edges[f.At].DownSince; !d.IsZero() {
		down := f.Now.Sub(d)
		if down < FailAfter {
			return next, "", fmt.Sprintf("%s has been down for %s (it leaves after %s)", f.At, round(down), FailAfter)
		}
		if to := firstUp(f.At); to != "" {
			return next, to, fmt.Sprintf("%s has been down for %s; %s is up", f.At, round(down), to)
		}
		return next, "", fmt.Sprintf("%s has been down for %s, and no other host is up", f.At, round(down))
	}
	for _, h := range hosts[:at] {
		if u := next.Edges[h].UpSince; !u.IsZero() && upNow(h) {
			if up := f.Now.Sub(u); up >= HealAfter {
				return next, h, fmt.Sprintf("%s (preferred to %s) has been up for %s", h, f.At, round(up))
			} else {
				return next, "", fmt.Sprintf("%s (preferred to %s) has been up for %s (it comes back after %s)", h, f.At, round(up), HealAfter)
			}
		}
	}
	return next, "", fmt.Sprintf("it points at %s, which serves", f.At)
}

func round(d time.Duration) time.Duration { return d.Round(time.Second) }
