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

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const moveFleet = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, edge: true}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, edge: true}
  prometheus: {tailnet: 100.64.0.3, public: 192.0.2.3, role: worker, edge: true}
failover_groups:
  c:
    home: atlas
    backups: [prometheus]
    decider: prometheus
    marker: docker/failover/PROMOTED-C
    check: {url: "https://git.example.dev/"}
    receive: {}
services:
  gitea:
    compose: docker/gitea
    home: atlas
    fallbacks: [prometheus]
    failover: c
    data: [{path: docker/gitea/data/gitea/gitea.db, kind: sqlite}]
    replica: {mode: on, install: true, schedule: "every 30m"}
dns:
  targets: [{name: edge3.example.dev, group: c}]
  default: edge3.example.dev
`

// fakeQuiet answers every request done (or a stop still running, when slow), and remembers them.
type fakeQuiet struct {
	asked []string
	slow  bool
}

func (q *fakeQuiet) Quiesce(_ context.Context, home, group, ref string, start bool) (api.ReceiveStatus, error) {
	q.asked = append(q.asked, map[bool]string{false: "stop ", true: "start "}[start]+home+" "+group)
	if q.slow && !start {
		return api.ReceiveStatus{Status: state.PlanFailed, Error: "still running"}, nil
	}
	return api.ReceiveStatus{Status: state.PlanDone}, nil
}

func (q *fakeQuiet) QuiesceStatus(context.Context, string, string, string, bool) (api.ReceiveStatus, error) {
	return api.ReceiveStatus{Status: state.PlanDone}, nil
}

type memDNS map[string]string

func (d memDNS) Address(_ context.Context, n string) (string, error) { return d[n], nil }
func (d memDNS) Point(_ context.Context, n, a string) error          { d[n] = a; return nil }

// docs/rollout/gitea-move.md P2: a move is a promotion's steps with the home stopped first and the stopped home's last copy installed (the marker set before it,
// so this host's replica keeps away). A failure before the first copy is healthy undoes all of it, the home's services started again.
func TestAMoveStopsTheHomeTakesTheLastCopyAndPointsTheTarget(t *testing.T) {
	m := load(t, moveFleet)
	home := t.TempDir()
	q := &fakeQuiet{}
	dns := memDNS{"edge3.example.dev": "192.0.2.1"}
	var copied []string
	copyErr := error(nil)
	compose := &moveCompose{}
	marker := filepath.Join(home, "docker/failover/PROMOTED-C")
	markerSet := func() bool { _, err := os.Stat(marker); return err == nil }
	b := Backup{M: m, Group: "c", Self: "prometheus", HomeDir: home, Quiet: q,
		Steps:    &executor.Steps{Home: home, DNS: dns, Compose: compose, Sleep: noSleep},
		LastCopy: func(_ context.Context, svc string) error { copied = append(copied, svc); return copyErr }}
	p, err := MovePlan(b)
	if err != nil {
		t.Fatal(err)
	}
	want := "check edge3.example.dev points at atlas\nstop the group's services on atlas\nset the promoted marker docker/failover/PROMOTED-C\n" +
		"take atlas's last copy of gitea and install it here\nstart docker/gitea <\npoint edge3.example.dev at prometheus"
	if got := names(p); got != want || p.Kind != KindMove {
		t.Fatalf("the move:\n%s", got)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := &executor.Runner{DB: db}

	run := func() string {
		t.Helper()
		q.asked, copied, compose.calls = nil, nil, nil
		p, err := MovePlan(b)
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.Run(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		return res.Status
	}

	// the last copy fails: nothing started here, the marker cleared, the home started again, DNS untouched
	copyErr = errors.New("the owner is gone")
	if st := run(); st != state.PlanUndone || strings.Join(q.asked, ", ") != "stop atlas c, start atlas c" || len(compose.calls) != 0 ||
		dns["edge3.example.dev"] != "192.0.2.1" || markerSet() {
		t.Errorf("a failed last copy: %s %v %v %v marker %v", st, q.asked, compose.calls, dns, markerSet())
	}
	copyErr = nil

	// a start that fails part way stops what it started before the home is started again: never two writers
	compose.fail = errors.New("one container would not start")
	if st := run(); st != state.PlanUndone || strings.ReplaceAll(strings.Join(compose.calls, ", "), home+"/", "") != "up docker/gitea, stop docker/gitea" ||
		strings.Join(q.asked, ", ") != "stop atlas c, start atlas c" || markerSet() || dns["edge3.example.dev"] != "192.0.2.1" {
		t.Errorf("a failed start: %s %v %v marker %v", st, compose.calls, q.asked, markerSet())
	}
	compose.fail = nil

	// a stop that does not end: the step waits for it, then starts the home again itself (a failed step's Undo is never run)
	q.slow = true
	if st := run(); st != state.PlanUndone || !strings.HasSuffix(strings.Join(q.asked, ", "), "start atlas c") || len(copied) != 0 {
		t.Errorf("a stop that does not end: %s %v %v", st, q.asked, copied)
	}
	q.slow = false

	if st := run(); st != state.PlanDone || strings.Join(q.asked, ", ") != "stop atlas c" || dns["edge3.example.dev"] != "192.0.2.3" ||
		strings.Join(copied, ",") != "gitea" || strings.ReplaceAll(strings.Join(compose.calls, ", "), home+"/", "") != "up docker/gitea" || !markerSet() {
		t.Errorf("moved: %v %v %v %v marker %v", q.asked, dns, copied, compose.calls, markerSet())
	}

	// a target already pointed elsewhere: the group is not at home, and nothing is stopped
	if st := run(); st != state.PlanUndone || len(q.asked) != 0 {
		t.Errorf("not at home: %s %v", st, q.asked)
	}

	// what a move cannot do
	for name, bad := range map[string]Backup{
		"no last copy":         {M: m, Group: "c", Self: "prometheus", HomeDir: home, Quiet: q, Steps: b.Steps},
		"not the first backup": {M: m, Group: "c", Self: "heracles", HomeDir: home, Quiet: q, Steps: b.Steps, LastCopy: b.LastCopy},
	} {
		if _, err := MovePlan(bad); err == nil {
			t.Errorf("%s: built", name)
		}
	}
}

type moveCompose struct {
	calls []string
	fail  error
}

func (c *moveCompose) Up(_ context.Context, dir string, s ...string) error {
	c.calls = append(c.calls, "up "+dir)
	return c.fail
}

func (c *moveCompose) Stop(_ context.Context, dir string, s ...string) error {
	c.calls = append(c.calls, "stop "+dir)
	return nil
}

func noSleep(context.Context, time.Duration) error { return nil }
