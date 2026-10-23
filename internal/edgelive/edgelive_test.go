// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package edgelive

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)

func at(min float64) time.Time { return t0.Add(time.Duration(min * float64(time.Minute))) }

var hosts = []string{"atlas", "heracles"}

// run looks every 30 s from minute from to minute to, with up giving each host's health at a minute, and moves the target as it decides. It
// returns the moves, as "minute:host".
func run(st *State, point *string, from, to float64, up func(m float64) map[string]bool) []string {
	var moves []string
	for m := from; m <= to; m += 0.5 {
		var dest string
		*st, dest, _ = Decide(*st, Facts{Now: at(m), Up: up(m), At: *point}, hosts)
		if dest != "" {
			*point = dest
			moves = append(moves, strings.TrimSuffix(strings.TrimSuffix(time.Duration(m*float64(time.Minute)).String(), "0s"), "m")+":"+dest)
		}
	}
	return moves
}

func both(a, h bool) map[string]bool { return map[string]bool{"atlas": a, "heracles": h} }

func TestATargetLeavesAFailedEdgeAndComesBack(t *testing.T) {
	st, point := State{}, "atlas"
	// atlas fails from minute 5 to minute 20
	moves := run(&st, &point, 0, 40, func(m float64) map[string]bool { return both(m < 5 || m >= 20, true) })
	want := []string{"7:heracles", "30:atlas"} // down 2 min, then up 10 min
	if strings.Join(moves, " ") != strings.Join(want, " ") {
		t.Fatalf("moves %v, want %v", moves, want)
	}
}

func TestABlipDoesNotMoveIt(t *testing.T) {
	st, point := State{}, "atlas"
	moves := run(&st, &point, 0, 30, func(m float64) map[string]bool { return both(m < 5 || m >= 6.5, true) })
	if len(moves) != 0 {
		t.Fatalf("moved on a 90 s blip: %v", moves)
	}
}

func TestADeciderThatSeesNothingLeavesIt(t *testing.T) {
	st, point := State{}, "atlas"
	moves := run(&st, &point, 0, 30, func(m float64) map[string]bool { return both(m < 5, m < 5) })
	if len(moves) != 0 || point != "atlas" {
		t.Fatalf("moved with every edge down: %v", moves)
	}
}

func TestUnknownIsNoNews(t *testing.T) {
	st, point := State{}, "atlas"
	// atlas fails at 5; from 6 to 10 nothing is known; the time down keeps counting from 5
	moves := run(&st, &point, 0, 12, func(m float64) map[string]bool {
		switch {
		case m < 5:
			return both(true, true)
		case m < 6:
			return both(false, true)
		case m < 10:
			return nil
		}
		return both(false, true)
	})
	if strings.Join(moves, " ") != "10:heracles" {
		t.Fatalf("moves %v", moves)
	}
}

func TestAFlappingPreferredEdgeIsNotTakenBack(t *testing.T) {
	st, point := State{}, "heracles"
	// atlas is up 8 min, down 1, up 8, ...: never 10 in a row
	moves := run(&st, &point, 0, 60, func(m float64) map[string]bool { return both(int(m)%9 != 8, true) })
	if len(moves) != 0 {
		t.Fatalf("moves %v", moves)
	}
}

func TestATargetAtNoneOfItsHostsGoesToTheFirstUp(t *testing.T) {
	_, to, why := Decide(State{}, Facts{Now: t0, Up: both(false, true), At: ""}, hosts)
	if to != "heracles" {
		t.Fatalf("to %q (%s)", to, why)
	}
	_, to, _ = Decide(State{}, Facts{Now: t0, Up: both(false, false), At: ""}, hosts)
	if to != "" {
		t.Fatalf("to %q with nothing up", to)
	}
}
