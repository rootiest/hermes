// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package placement

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const fleet = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
  hestia: {tailnet: 100.64.0.9, role: standalone}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  vaultwarden: {compose: docker/vw, home: atlas, fallbacks: [heracles]}
  wakapi: {compose: docker/wakapi, home: atlas}
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b}
`

func load(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(fleet))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

var t0 = time.Date(2026, 10, 19, 2, 0, 0, 0, time.UTC)

func TestDeriveFromTheMarkers(t *testing.T) {
	m := load(t)
	markers := map[string]state.Marker{"heracles": {Host: "heracles", Seen: t0}, "atlas": {Host: "atlas", Seen: t0}}
	gs := Derive(m, markers, nil, t0)
	if len(gs) != 2 || gs[0].Name != "a" || gs[1].Name != "b" {
		t.Fatalf("%+v", gs)
	}
	a := gs[0]
	if a.Owner != "atlas" || a.Promoted || a.Epoch != 1 || !a.Since.Equal(t0) || a.Decider != "heracles" || a.Stale ||
		a.Reason != "at home: heracles has no docker/standby/PROMOTED" {
		t.Errorf("a at home: %+v", a)
	}
	if want := []Service{{ID: "gitea"}, {ID: "vaultwarden", Adopted: true}}; !slices.Equal(a.Services, want) {
		t.Errorf("a's services: %+v", a.Services)
	}
	if b := gs[1]; b.Owner != "heracles" || b.Decider != "atlas" || !slices.Equal(b.Services, []Service{{ID: "hub"}}) {
		t.Errorf("b at home: %+v", b)
	}

	// heracles promotes group a: the owner changes and the epoch grows; b is untouched
	prev := map[string]state.Placement{
		"a": {Group: "a", Owner: "atlas", Epoch: 1, Since: t0},
		"b": {Group: "b", Owner: "heracles", Epoch: 1, Since: t0},
	}
	later := t0.Add(time.Hour)
	markers["heracles"] = state.Marker{Host: "heracles", Present: true, Seen: later}
	markers["atlas"] = state.Marker{Host: "atlas", Seen: later}
	gs = Derive(m, markers, prev, later)
	if a := gs[0]; a.Owner != "heracles" || !a.Promoted || a.Epoch != 2 || !a.Since.Equal(later) || a.Reason != "promoted: heracles has docker/standby/PROMOTED" {
		t.Errorf("a promoted: %+v", a)
	}
	if b := gs[1]; b.Owner != "heracles" || b.Promoted || b.Epoch != 1 || !b.Since.Equal(t0) {
		t.Errorf("b keeps its epoch: %+v", b)
	}
}

func TestDeriveFailsStatic(t *testing.T) {
	m := load(t)
	prev := map[string]state.Placement{"a": {Group: "a", Owner: "heracles", Epoch: 4, Since: t0}}
	// atlas never heard from: b has no owner yet; heracles last heard long ago: a is as it was, and stale
	markers := map[string]state.Marker{"heracles": {Host: "heracles", Present: true, Seen: t0}}
	now := t0.Add(StaleAfter + time.Second)
	gs := Derive(m, markers, prev, now)
	if a := gs[0]; a.Owner != "heracles" || a.Epoch != 4 || !a.Stale || !a.Heard.Equal(t0) {
		t.Errorf("a: %+v", a)
	}
	if b := gs[1]; b.Owner != "" || b.Promoted || b.Epoch != 0 || !b.Stale || b.Reason != "atlas has not been heard from" {
		t.Errorf("b: %+v", b)
	}
	if a := Derive(m, markers, prev, t0.Add(StaleAfter))[0]; a.Stale {
		t.Errorf("not stale at exactly StaleAfter: %+v", a)
	}
	// never heard from, but recorded: the recorded owner stands
	gs = Derive(m, nil, prev, now)
	if a := gs[0]; a.Owner != "heracles" || a.Epoch != 4 || !a.Since.Equal(t0) || !a.Promoted || !a.Heard.IsZero() {
		t.Errorf("a from the record alone: %+v", a)
	}
}

type peers map[string]any // host -> bool, or an error

func (p peers) ask(_ context.Context, h string) (bool, error) {
	switch v := p[h].(type) {
	case bool:
		return v, nil
	case error:
		return false, v
	}
	return false, errors.New("unknown host")
}

func keeper(t *testing.T, self string, p peers, now *time.Time) (*Keeper, *[]string) {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var logs []string
	k := &Keeper{Self: self, Manifest: load(t), Home: t.TempDir(), DB: db, Peer: p.ask, Now: func() time.Time { return *now },
		Logf: func(f string, a ...any) { logs = append(logs, strings.TrimSpace(fmt.Sprintf(f, a...))) }}
	return k, &logs
}

func TestKeeperRecordsAndRemembers(t *testing.T) {
	now := t0
	p := peers{"atlas": false}
	k, logs := keeper(t, "heracles", p, &now)
	ctx := context.Background()
	if mk := k.OwnMarker(); mk == nil || mk.Present || mk.Path != "docker/standby/PROMOTED" {
		t.Fatalf("own marker: %+v", mk)
	}
	if err := k.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*logs) != 2 || (*logs)[0] != "placement: group a is served by atlas (epoch 1): at home: heracles has no docker/standby/PROMOTED" {
		t.Errorf("first owners are logged: %q", *logs)
	}

	// the bash watcher promotes group a here: the marker appears
	path := filepath.Join(k.Home, "docker/standby/PROMOTED")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, nil, 0o644)
	now = t0.Add(time.Minute)
	if err := k.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := k.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !v.Marker.Present || v.Host != "heracles" || v.Groups[0].Owner != "heracles" || v.Groups[0].Epoch != 2 || !v.Groups[0].Since.Equal(now) {
		t.Errorf("promoted: %+v", v)
	}
	if want := []Uncovered{{ID: "wakapi", Candidate: "a"}}; !slices.Equal(v.Uncovered, want) {
		t.Errorf("uncovered: %+v", v.Uncovered)
	}
	if len(*logs) != 3 || !strings.Contains((*logs)[2], "group a is served by heracles (epoch 2)") {
		t.Errorf("the change is logged once: %q", *logs)
	}
	// nothing changes: nothing is logged, and the epoch stays
	now = now.Add(time.Minute)
	k.Refresh(ctx)
	if len(*logs) != 3 {
		t.Errorf("a refresh without a change logs nothing: %q", *logs)
	}

	// atlas stops answering: the error says so, group b stays as it was and turns stale later
	p["atlas"] = errors.New("connection refused")
	err = k.Refresh(ctx)
	if err == nil || !strings.Contains(err.Error(), "atlas: connection refused") {
		t.Errorf("refresh error: %v", err)
	}
	now = now.Add(StaleAfter + time.Minute)
	k.Refresh(ctx)
	v, _ = k.View(ctx)
	if b := v.Groups[1]; b.Owner != "heracles" || b.Epoch != 1 || !b.Stale {
		t.Errorf("b, atlas silent: %+v", b)
	}
	if a := v.Groups[0]; a.Stale || a.Owner != "heracles" {
		t.Errorf("a is read from this host's own file, never stale: %+v", a)
	}
}

func TestAHostWithNoMarkerAsksOnly(t *testing.T) {
	now := t0
	asked := []string{}
	k, _ := keeper(t, "hestia", nil, &now)
	k.Peer = func(_ context.Context, h string) (bool, error) { asked = append(asked, h); return h == "atlas", nil }
	if k.OwnMarker() != nil {
		t.Error("hestia has no marker")
	}
	if err := k.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"atlas", "heracles"}) {
		t.Errorf("asked %v", asked)
	}
	v, _ := k.View(context.Background())
	if v.Marker != nil || v.Groups[1].Owner != "atlas" || !v.Groups[1].Promoted {
		t.Errorf("%+v", v)
	}
}

func TestThePlacementLeavesADrillGroupOut(t *testing.T) {
	y := strings.Replace(fleet, "services:\n", "  d: {home: atlas, backups: [heracles], drill: true, marker: docker/failover/PROMOTED-DRILL}\nservices:\n  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}\n", 1)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	gs := Derive(m, map[string]state.Marker{"heracles": {Host: "heracles", Seen: t0}, "atlas": {Host: "atlas", Seen: t0}}, nil, t0)
	if len(gs) != 2 || gs[0].Name != "a" || gs[1].Name != "b" {
		t.Errorf("hosts report only their promoted_marker, which cannot speak for a drill group: %+v", gs)
	}
}
