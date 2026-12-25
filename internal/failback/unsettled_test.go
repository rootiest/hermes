// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type targetAt struct {
	addr string
	err  error
}

func (d targetAt) Address(context.Context, string) (string, error) { return d.addr, d.err }
func (targetAt) Point(context.Context, string, string) error       { return errors.New("not in this test") }

// What a promotion left is read from its record, the marker and the target, not from the decider's state.
func TestUnsettledPromotions(t *testing.T) {
	const here, home, other = "192.0.2.2", "192.0.2.1", "192.0.2.9"
	nopool := strings.Replace(plansFleet, ", pool: f15a7c0dc359306842f7b06d06e9638c", "", 1)
	m := load(t, nopool+"dns:\n  targets: [{name: edge1.example.dev, group: a}, {name: edge2.example.dev, group: b}]\n  default: edge1.example.dev\n")
	own, superseded := "2026-10-26T01:00:00Z\n", "2026-10-26T01:00:00Z\nsuperseded by atlas at 2026-10-26T02:00:00Z\n"
	for _, c := range []struct {
		name     string
		status   string
		done     int
		errText  string
		marker   string
		ran      string
		dns      targetAt
		promoted bool
		want     failover.Left
	}{
		{name: "none", want: failover.LeftNothing},
		{name: "stopped before a copy started", status: state.PlanRunning, done: 2, marker: own, want: failover.LeftShort},
		{name: "stopped with a copy running", status: state.PlanRunning, done: 4, marker: own, ran: "pocket-id runs here", dns: targetAt{addr: here}, want: failover.LeftBegun},
		{name: "its undo failed", status: state.PlanFailed, done: 1, errText: "step 4: no\nundoing step 1 (point the target): no", want: failover.LeftShort},
		{name: "past its point of no return", status: state.PlanRunning, done: 6, marker: own, dns: targetAt{addr: here}, want: failover.LeftBegun},
		{name: "done, not saved", status: state.PlanDone, done: 7, marker: own, dns: targetAt{addr: here}, want: failover.LeftDone},
		{name: "done, and failed back since by hand", status: state.PlanDone, done: 7, dns: targetAt{addr: home}, want: failover.LeftNothing},
		{name: "done, and superseded", status: state.PlanDone, done: 7, marker: superseded, dns: targetAt{addr: other}, want: failover.LeftNothing},
		{name: "done, and the group is elsewhere", status: state.PlanDone, done: 7, marker: own, dns: targetAt{addr: home}, want: failover.LeftUnclear},
		{name: "done, and the target cannot be read", status: state.PlanDone, done: 7, marker: own, dns: targetAt{err: errors.New("no answer")}, want: failover.LeftUnclear},
		{name: "superseded while it ran", status: state.PlanFailed, done: 4, errText: "superseded by atlas's promotion: a person reconciles", marker: superseded, want: failover.LeftUnclear},
		{name: "undone", status: state.PlanUndone, want: failover.LeftNothing},
		{name: "known to the state", status: state.PlanDone, done: 7, marker: own, promoted: true, dns: targetAt{addr: here}, want: failover.LeftNothing},
	} {
		dir := t.TempDir()
		db, err := state.Open(filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		b := Backup{M: m, Group: "a", Self: "heracles", HomeDir: dir, Steps: &executor.Steps{Home: dir, DNS: c.dns},
			Ran: func(context.Context, time.Time) (string, error) { return c.ran, nil }}
		if c.status != "" {
			p, err := PromotePlan(b)
			if err != nil {
				t.Fatal(err)
			}
			db.CreatePlan(context.Background(), state.Plan{ID: "p", Group: "a", Kind: KindPromote, Steps: p.Names(), Created: time.Unix(1, 0)})
			db.UpdatePlan(context.Background(), "p", c.done, c.status, c.errText, time.Unix(2, 0))
		}
		if c.marker != "" {
			os.MkdirAll(filepath.Join(dir, "docker/standby"), 0o755)
			os.WriteFile(filepath.Join(dir, "docker/standby/PROMOTED"), []byte(c.marker), 0o644)
		}
		got, why := Unsettled(context.Background(), &executor.Runner{DB: db}, b, c.promoted)
		if got != c.want || (got == failover.LeftUnclear) != (why != "") {
			t.Errorf("%s: %v (%s), want %v", c.name, got, why, c.want)
		}
		db.Close()
	}
}

// The same of a group the state says is promoted: its failback.
func TestUnsettledFailbacks(t *testing.T) {
	const here, home = "192.0.2.2", "192.0.2.1"
	nopool := strings.Replace(plansFleet, ", pool: f15a7c0dc359306842f7b06d06e9638c", "", 1)
	m := load(t, nopool+"dns:\n  targets: [{name: edge1.example.dev, group: a}, {name: edge2.example.dev, group: b}]\n  default: edge1.example.dev\n")
	// steps: three stops, readable, lend, ask (6, the point of no return), two checks, close the window, point the target, clear the marker, ...
	for _, c := range []struct {
		name    string
		status  string
		done    int
		errText string
		marked  bool
		runs    string
		dns     targetAt
		want    failover.Left
	}{
		{name: "none", marked: true, dns: targetAt{addr: here}, want: failover.LeftNothing},
		{name: "none, and the target cannot be read", marked: true, dns: targetAt{err: errors.New("no answer")}, want: failover.LeftNothing},
		{name: "none, and the group is elsewhere", marked: true, dns: targetAt{addr: home}, want: failover.LeftUnclear},
		{name: "moved home by hand, and nothing is left here", dns: targetAt{addr: home}, want: failover.LeftDone},
		{name: "moved home by hand, and a copy still runs here", runs: "gitea runs here", dns: targetAt{addr: home}, want: failover.LeftUnclear},
		{name: "another backup has it, and nothing is left here", dns: targetAt{addr: "192.0.2.9"}, want: failover.LeftUnclear},
		{name: "stopped while the copies stop", status: state.PlanRunning, done: 2, marked: true, want: failover.LeftShort},
		{name: "stopped before the home was asked", status: state.PlanRunning, done: 4, marked: true, want: failover.LeftShort},
		{name: "stopped while the home was asked", status: state.PlanRunning, done: 5, marked: true, want: failover.LeftBegun},
		{name: "its undo failed after the home refused", status: state.PlanFailed, done: 2, errText: "step 6: refused\nundoing step 2 (stop docker/pocket-id): no", marked: true, want: failover.LeftShort},
		{name: "past its point of no return", status: state.PlanFailed, done: 9, errText: "step 10: no; past the point of no return, nothing is undone", marked: true, want: failover.LeftBegun},
		{name: "done, not saved", status: state.PlanDone, done: 12, want: failover.LeftDone},
	} {
		dir := t.TempDir()
		db, err := state.Open(filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		b := Backup{M: m, Group: "a", Self: "heracles", HomeDir: dir, Steps: &executor.Steps{Home: dir, DNS: c.dns},
			Ran: func(context.Context, time.Time) (string, error) { return c.runs, nil }}
		if c.status != "" {
			p, err := FailbackPlan(b)
			if err != nil {
				t.Fatal(err)
			}
			if !p.Steps[5].Commit {
				t.Fatalf("the point of no return is not step 6:\n%s", names(p))
			}
			db.CreatePlan(context.Background(), state.Plan{ID: "p", Group: "a", Kind: KindFailback, Steps: p.Names(), Created: time.Unix(1, 0)})
			db.UpdatePlan(context.Background(), "p", c.done, c.status, c.errText, time.Unix(2, 0))
		}
		if c.marked {
			os.MkdirAll(filepath.Join(dir, "docker/standby"), 0o755)
			os.WriteFile(filepath.Join(dir, "docker/standby/PROMOTED"), []byte("2026-10-26T01:00:00Z\n"), 0o644)
		}
		if got, why := Unsettled(context.Background(), &executor.Runner{DB: db}, b, true); got != c.want || (got == failover.LeftUnclear) != (why != "") {
			t.Errorf("%s: %v (%s), want %v", c.name, got, why, c.want)
		}
		db.Close()
	}
}
