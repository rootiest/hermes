// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"errors"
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

// fakeQuiet answers every request done, and remembers them.
type fakeQuiet struct{ asked []string }

func (q *fakeQuiet) Quiesce(_ context.Context, home, group, ref string, start bool) (api.ReceiveStatus, error) {
	q.asked = append(q.asked, map[bool]string{false: "stop ", true: "start "}[start]+home+" "+group)
	return api.ReceiveStatus{Status: state.PlanDone}, nil
}

func (q *fakeQuiet) QuiesceStatus(context.Context, string, string, string, bool) (api.ReceiveStatus, error) {
	return api.ReceiveStatus{Status: state.PlanDone}, nil
}

type memDNS map[string]string

func (d memDNS) Address(_ context.Context, n string) (string, error) { return d[n], nil }
func (d memDNS) Point(_ context.Context, n, a string) error          { d[n] = a; return nil }

// docs/m4f.md P2: a move is a promotion's steps with the home stopped first and the stopped home's last copy installed (the marker set before it,
// so this host's replica keeps away). A failure before the first copy is healthy undoes all of it, the home's services started again.
func TestAMoveStopsTheHomeTakesTheLastCopyAndPointsTheTarget(t *testing.T) {
	m := load(t, moveFleet)
	home := t.TempDir()
	q := &fakeQuiet{}
	dns := memDNS{"edge3.example.dev": "192.0.2.1"}
	var copied []string
	copyErr := error(nil)
	b := Backup{M: m, Group: "c", Self: "prometheus", HomeDir: home, Quiet: q,
		Steps:    &executor.Steps{Home: home, DNS: dns, Compose: &moveCompose{}, Sleep: noSleep},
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

	// the last copy fails: nothing started here, the marker cleared, the home started again, DNS untouched
	copyErr = errors.New("the owner is gone")
	res, err := r.Run(context.Background(), p)
	if err != nil || res.Status != state.PlanUndone {
		t.Fatalf("%+v %v", res, err)
	}
	if strings.Join(q.asked, ", ") != "stop atlas c, start atlas c" || dns["edge3.example.dev"] != "192.0.2.1" {
		t.Errorf("undone: %v %v", q.asked, dns)
	}

	q.asked, copyErr = nil, nil
	p, _ = MovePlan(b)
	if res, err := r.Run(context.Background(), p); err != nil || res.Status != state.PlanDone {
		t.Fatalf("%+v %v", res, err)
	}
	if strings.Join(q.asked, ", ") != "stop atlas c" || dns["edge3.example.dev"] != "192.0.2.3" || strings.Join(copied, ",") != "gitea,gitea" {
		t.Errorf("moved: %v %v %v", q.asked, dns, copied)
	}

	// a target already pointed elsewhere: the group is not at home, and nothing is stopped
	q.asked = nil
	p, _ = MovePlan(b)
	if res, _ := r.Run(context.Background(), p); res.Status != state.PlanUndone || len(q.asked) != 0 {
		t.Errorf("not at home: %+v %v", res, q.asked)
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

type moveCompose struct{ calls []string }

func (c *moveCompose) Up(_ context.Context, dir string, s ...string) error {
	c.calls = append(c.calls, "up "+dir)
	return nil
}

func (c *moveCompose) Stop(_ context.Context, dir string, s ...string) error {
	c.calls = append(c.calls, "stop "+dir)
	return nil
}

func noSleep(context.Context, time.Duration) error { return nil }
