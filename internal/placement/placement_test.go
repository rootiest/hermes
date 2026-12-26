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
	markers := map[string]state.GroupMarker{"a": {Group: "a", Seen: t0}, "b": {Group: "b", Seen: t0}} // a's first backup is heracles, b's is atlas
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
	markers["a"] = state.GroupMarker{Group: "a", Present: true, Seen: later}
	markers["b"] = state.GroupMarker{Group: "b", Seen: later}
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
	markers := map[string]state.GroupMarker{"a": {Group: "a", Present: true, Seen: t0}}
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

func (p peers) ask(_ context.Context, h, _ string) (bool, time.Time, error) {
	switch v := p[h].(type) {
	case bool:
		return v, time.Time{}, nil
	case error:
		return false, time.Time{}, v
	}
	return false, time.Time{}, errors.New("unknown host")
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
	if err == nil || !strings.Contains(err.Error(), "atlas (group b): connection refused") {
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
	k.Peer = func(_ context.Context, h, _ string) (bool, time.Time, error) {
		asked = append(asked, h)
		return h == "atlas", time.Time{}, nil
	}
	if k.OwnMarker() != nil {
		t.Error("hestia has no marker")
	}
	if err := k.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"heracles", "atlas"}) { // by group: a's first backup is heracles, b's is atlas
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
	gs := Derive(m, map[string]state.GroupMarker{"a": {Group: "a", Seen: t0}, "b": {Group: "b", Seen: t0}}, nil, t0)
	if len(gs) != 2 || gs[0].Name != "a" || gs[1].Name != "b" {
		t.Errorf("hosts report only their promoted_marker, which cannot speak for a drill group: %+v", gs)
	}
}

// A group with its own marker on a host that has no promoted_marker of its own (group C, the Gitea pilot: Prometheus). The host's marker is the
// group's; before the fix OwnMarker was nil there and Refresh dereferenced it, so Hermes on Prometheus crashed within a second of starting with
// that manifest (2026-10-24).
func TestAGroupsOwnMarkerOnAHostWithNoneOfItsOwn(t *testing.T) {
	const y = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
  prometheus: {tailnet: 100.64.0.3, role: worker}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  c: {home: atlas, backups: [prometheus], marker: docker/failover/PROMOTED-C}
  d: {home: atlas, backups: [heracles], marker: docker/failover/PROMOTED-DRILL, drill: true}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [prometheus], failover: c}
  vault: {compose: docker/vw, home: atlas, fallbacks: [heracles], failover: a}
`
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	now := t0
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mk := func(self string, peer func(context.Context, string, string) (bool, time.Time, error)) *Keeper {
		return &Keeper{Self: self, Manifest: m, Home: t.TempDir(), DB: db, Peer: peer, Now: func() time.Time { return now }, Logf: t.Logf}
	}
	k := mk("prometheus", func(_ context.Context, h, _ string) (bool, time.Time, error) { return false, time.Time{}, nil })
	if got := k.OwnMarker(); got == nil || got.Present || got.Path != "docker/failover/PROMOTED-C" {
		t.Fatalf("prometheus's marker is group c's: %+v", got)
	}
	if err := k.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _ := k.View(context.Background())
	if v.Marker == nil || v.Groups[1].Name != "c" || v.Groups[1].Owner != "atlas" || v.Groups[1].Promoted {
		t.Fatalf("at home: %+v", v)
	}
	// the marker appears (a move sets it): the group is served from here
	os.MkdirAll(filepath.Join(k.Home, "docker/failover"), 0o755)
	os.WriteFile(filepath.Join(k.Home, "docker/failover/PROMOTED-C"), nil, 0o644)
	now = t0.Add(time.Minute)
	if err := k.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _ = k.View(context.Background())
	if !v.Marker.Present || v.Groups[1].Owner != "prometheus" || !v.Groups[1].Promoted || !strings.Contains(v.Groups[1].Reason, "PROMOTED-C") {
		t.Errorf("promoted: %+v", v.Groups[1])
	}
	// heracles keeps its host-level marker for group a (group d's is a drill's own)
	h := mk("heracles", func(context.Context, string, string) (bool, time.Time, error) { return false, time.Time{}, nil })
	if got := h.OwnMarker(); got == nil || got.Path != "docker/standby/PROMOTED" {
		t.Errorf("heracles: %+v", got)
	}
	// a host with no marker at all (a first backup of nothing, with none configured) is not a crash either
	delete(m.Hosts, "prometheus")
	m.Hosts["prometheus"] = manifest.Host{Tailnet: "100.64.0.3", Role: manifest.RoleWorker}
	g := m.FailoverGroups["c"]
	g.Marker = ""
	m.FailoverGroups["c"] = g
	bare := mk("prometheus", func(context.Context, string, string) (bool, time.Time, error) { return false, time.Time{}, nil })
	if bare.OwnMarker() != nil {
		t.Error("no marker anywhere")
	}
	if err := bare.Refresh(context.Background()); err != nil {
		t.Errorf("a host with no marker: %v", err)
	}
}

// A host that is the first backup of two groups (heracles: group a with the host's promoted_marker, and group c, home prometheus, with a marker of its
// own): each group has its own word, kept and read apart, and a peer is asked about each group by name (docs/rollout/gitea-move.md).
func TestAHostThatBacksUpTwoGroupsHasAMarkerForEach(t *testing.T) {
	const y = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
  prometheus: {tailnet: 100.64.0.3, role: worker}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  c: {home: prometheus, backups: [heracles], marker: docker/failover/PROMOTED-C}
services:
  vault: {compose: docker/vw, home: atlas, fallbacks: [heracles], failover: a}
  gitea: {compose: docker/gitea, home: prometheus, fallbacks: [heracles], failover: c}
`
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	now := t0
	newKeeper := func(self string, peer func(context.Context, string, string) (bool, time.Time, error)) *Keeper {
		db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return &Keeper{Self: self, Manifest: m, Home: t.TempDir(), DB: db, Peer: peer, Now: func() time.Time { return now }, Logf: t.Logf}
	}
	ctx := context.Background()

	// on heracles: only group c's marker is there: c is served from here, a is at home
	h := newKeeper("heracles", nil)
	os.MkdirAll(filepath.Join(h.Home, "docker/failover"), 0o755)
	os.WriteFile(filepath.Join(h.Home, "docker/failover/PROMOTED-C"), nil, 0o644)
	if err := h.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	v, _ := h.View(ctx)
	if len(v.Markers) != 2 || v.Markers[0] != (GroupMarker{Group: "a", Path: "docker/standby/PROMOTED"}) ||
		v.Markers[1] != (GroupMarker{Group: "c", Path: "docker/failover/PROMOTED-C", Present: true}) {
		t.Fatalf("its markers, by group: %+v", v.Markers)
	}
	if v.Marker != nil {
		t.Errorf("a build from before group markers asks for one marker and uses it for every group the host backs up: a host that backs up two gives it none, "+
			"so that it is not read as the second group's too: %+v", v.Marker)
	}
	if v.Groups[0].Name != "a" || v.Groups[0].Owner != "atlas" || v.Groups[0].Promoted || v.Groups[1].Owner != "heracles" || !v.Groups[1].Promoted {
		t.Errorf("a at home, c served by heracles: %+v", v.Groups)
	}

	// on atlas: each group's first backup is asked about that group, and the answers do not mix
	var asked []string
	a := newKeeper("atlas", func(_ context.Context, host, group string) (bool, time.Time, error) {
		asked = append(asked, host+" "+group)
		return group == "a", time.Time{}, nil // heracles has group a's marker, not c's
	})
	if err := a.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"heracles a", "heracles c"}) {
		t.Errorf("asked %v", asked)
	}
	v, _ = a.View(ctx)
	if v.Groups[0].Owner != "heracles" || !v.Groups[0].Promoted || v.Groups[1].Owner != "prometheus" || v.Groups[1].Promoted {
		t.Errorf("a promoted on heracles, c at home on prometheus: %+v", v.Groups)
	}
}

// The marker a build from before group markers asks for is still given by a host that backs up one group (what it was always).
func TestAHostThatBacksUpOneGroupStillGivesTheSingleMarker(t *testing.T) {
	now := t0
	k, _ := keeper(t, "heracles", peers{"atlas": false}, &now)
	v, err := k.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v.Marker == nil || v.Marker.Path != "docker/standby/PROMOTED" || len(v.Markers) != 1 || v.Markers[0].Group != "a" {
		t.Errorf("%+v %+v", v.Marker, v.Markers)
	}
}

// group C with a second backup (docs/rollout/second-backup.md): home prometheus, heracles, then atlas, its own marker on both; atlas is group b's first backup too.
const twoBackups = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
  prometheus: {tailnet: 100.64.0.3, role: worker}
failover_groups:
  b: {home: heracles, backups: [atlas]}
  c: {home: prometheus, backups: [heracles, atlas], marker: docker/failover/PROMOTED-C}
services:
  hub: {compose: docker/hub, home: heracles, fallbacks: [atlas], failover: b}
  gitea: {compose: docker/gitea, home: prometheus, fallbacks: [heracles, atlas], failover: c}
`

func loadTwo(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(twoBackups))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The owner is the backup whose marker is present; of two, the newer promotion (a marker with no time is the oldest, a tie goes to the first
// backup); none among those heard, the home. The first backup's word is kept under the group, the second's under the group and host.
func TestDeriveFromEveryBackupsWord(t *testing.T) {
	m := loadTwo(t)
	h := func(present bool, since time.Time) state.GroupMarker {
		return state.GroupMarker{Group: "c", Present: present, Since: since, Seen: t0}
	}
	a := func(present bool, since time.Time) state.GroupMarker {
		w := h(present, since)
		w.Host = "atlas"
		return w
	}
	early, late := t0.Add(-time.Hour), t0.Add(-time.Minute)
	for name, c := range map[string]struct {
		words       []state.GroupMarker
		owner, why  string
		wordsListed int
	}{
		"both say no":          {[]state.GroupMarker{h(false, time.Time{}), a(false, time.Time{})}, "prometheus", "at home: heracles and atlas have no docker/failover/PROMOTED-C", 2},
		"atlas holds it":       {[]state.GroupMarker{h(false, time.Time{}), a(true, late)}, "atlas", "promoted: atlas has docker/failover/PROMOTED-C", 2},
		"heracles holds it":    {[]state.GroupMarker{h(true, early), a(false, time.Time{})}, "heracles", "promoted: heracles has docker/failover/PROMOTED-C", 2},
		"both, atlas newer":    {[]state.GroupMarker{h(true, early), a(true, late)}, "atlas", "promoted: atlas has docker/failover/PROMOTED-C (the newest of 2 backups that have it)", 2},
		"both, heracles newer": {[]state.GroupMarker{h(true, late), a(true, early)}, "heracles", "", 2},
		"a time beats none":    {[]state.GroupMarker{h(true, time.Time{}), a(true, early)}, "atlas", "", 2},
		"neither has a time":   {[]state.GroupMarker{h(true, time.Time{}), a(true, time.Time{})}, "heracles", "", 2},
		"atlas never heard":    {[]state.GroupMarker{h(false, time.Time{})}, "prometheus", "at home: heracles has no docker/failover/PROMOTED-C", 1},
		"only atlas heard":     {[]state.GroupMarker{a(true, late)}, "atlas", "", 1},
		"neither heard":        {nil, "", "heracles and atlas have not been heard from", 0},
	} {
		words := map[string]state.GroupMarker{"b": {Group: "b", Seen: t0}}
		for _, w := range c.words {
			words[w.Key()] = w
		}
		g := Derive(m, words, nil, t0)[1]
		if g.Name != "c" || g.Owner != c.owner || (c.why != "" && g.Reason != c.why) || len(g.Words) != c.wordsListed {
			t.Errorf("%s: owner %q (%s), %d words; want %q (%s), %d", name, g.Owner, g.Reason, len(g.Words), c.owner, c.why, c.wordsListed)
		}
		if g.Owner == "atlas" && !g.Heard.Equal(t0) {
			t.Errorf("%s: heard is the owner's word: %v", name, g.Heard)
		}
	}
}

// Every backup is asked about the group, and each answers for every group it backs up, in any place: atlas for b (first) and c (second). Its single
// marker, for builds from before group markers, is still group b's: c's is not one it is the first backup of.
func TestEveryBackupIsAskedAndAnswers(t *testing.T) {
	m := loadTwo(t)
	now := t0
	newKeeper := func(self string, peer func(context.Context, string, string) (bool, time.Time, error)) *Keeper {
		db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return &Keeper{Self: self, Manifest: m, Home: t.TempDir(), DB: db, Peer: peer, Now: func() time.Time { return now }, Logf: t.Logf}
	}
	ctx := context.Background()
	promoted := t0.Add(-10 * time.Minute)

	// atlas holds group c: its marker says when the promotion began
	at := newKeeper("atlas", nil)
	os.MkdirAll(filepath.Join(at.Home, "docker/failover"), 0o755)
	os.WriteFile(filepath.Join(at.Home, "docker/failover/PROMOTED-C"), []byte(promoted.Format(time.RFC3339)+"\n"), 0o644)
	v, err := at.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []GroupMarker{{Group: "b", Path: "docker/failover/PROMOTED-REV"}, {Group: "c", Path: "docker/failover/PROMOTED-C", Present: true, Since: promoted}}
	if !slices.Equal(v.Markers, want) {
		t.Errorf("atlas's markers: %+v", v.Markers)
	}
	if v.Marker == nil || v.Marker.Path != "docker/failover/PROMOTED-REV" {
		t.Errorf("the single marker is group b's, as before: %+v", v.Marker)
	}

	// prometheus asks atlas about b, and both backups about c; each word is kept apart
	var asked []string
	p := newKeeper("prometheus", func(_ context.Context, host, group string) (bool, time.Time, error) {
		asked = append(asked, host+" "+group)
		if host == "atlas" && group == "c" {
			return true, promoted, nil
		}
		return false, time.Time{}, nil
	})
	if err := p.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"atlas b", "heracles c", "atlas c"}) {
		t.Errorf("asked %v", asked)
	}
	words, _ := p.DB.GroupMarkers(ctx)
	if w := words["c@atlas"]; !w.Present || !w.Since.Equal(promoted) || words["c"].Present || words["b"].Present {
		t.Errorf("the words: %+v", words)
	}
	v, _ = p.View(ctx)
	if c := v.Groups[1]; c.Owner != "atlas" || !c.Promoted || c.Epoch != 1 {
		t.Errorf("c is served by atlas: %+v", c)
	}

	// atlas stops answering: its last word stands (fail static)
	p.Peer = func(_ context.Context, host, _ string) (bool, time.Time, error) {
		if host == "atlas" {
			return false, time.Time{}, errors.New("no route")
		}
		return false, time.Time{}, nil
	}
	now = now.Add(time.Minute)
	if err := p.Refresh(ctx); err == nil {
		t.Error("atlas's silence is an error")
	}
	if v, _ = p.View(ctx); v.Groups[1].Owner != "atlas" {
		t.Errorf("still atlas: %+v", v.Groups[1])
	}
}

// D3 (docs/rollout/second-backup.md): a superseded marker is answered as not present, so it never makes its backup the owner again once the newer one fails back;
// the view says who superseded it.
func TestASupersededMarkerIsNoOwners(t *testing.T) {
	m := loadTwo(t)
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := t0
	k := &Keeper{Self: "heracles", Manifest: m, Home: t.TempDir(), DB: db, Now: func() time.Time { return now }, Logf: t.Logf,
		Peer: func(context.Context, string, string) (bool, time.Time, error) { return false, time.Time{}, nil }} // atlas has failed back
	os.MkdirAll(filepath.Join(k.Home, "docker/failover"), 0o755)
	os.WriteFile(filepath.Join(k.Home, "docker/failover/PROMOTED-C"), []byte("2026-10-19T01:00:00Z\nsuperseded by atlas at 2026-10-19T01:30:00Z\n"), 0o644)
	if err := k.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _ := k.View(context.Background())
	if c := v.Groups[1]; c.Owner != "prometheus" || c.Promoted {
		t.Errorf("at home, heracles's superseded marker aside: %+v", c)
	}
	var mk GroupMarker
	for _, x := range v.Markers {
		if x.Group == "c" {
			mk = x
		}
	}
	if mk.Present || mk.Superseded != "atlas" {
		t.Errorf("heracles's answer: %+v", mk)
	}
}

// Group c after a planned move (docs/rollout/gitea-move.md): the manifest makes atlas, the first backup it was moved to, its home, and prometheus its first
// backup, which does not answer for the group yet. Atlas's word that it had the marker does not become prometheus's.
func TestANewHomeIsNotTakenForPromotedByItsOldWord(t *testing.T) {
	ctx := context.Background()
	m := loadTwo(t)
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g := m.FailoverGroups["c"]
	g.Home, g.Backups = "prometheus", []string{"atlas", "heracles"}
	m.FailoverGroups["c"] = g
	k := &Keeper{Self: "hestia", Manifest: m, Home: t.TempDir(), DB: db, Now: func() time.Time { return t0 }, Logf: t.Logf,
		Peer: func(_ context.Context, host, group string) (bool, time.Time, error) {
			return host == "atlas" && group == "c", time.Time{}, nil
		}}
	if err := k.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	owner := func() string {
		ps, err := db.Placements(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return ps["c"].Owner
	}
	if owner() != "atlas" {
		t.Fatalf("moved to atlas: %q", owner())
	}
	g.Home, g.Backups = "atlas", []string{"prometheus", "heracles"}
	m.FailoverGroups["c"] = g
	k.Peer = func(_ context.Context, host, group string) (bool, time.Time, error) {
		if host == "prometheus" {
			return false, time.Time{}, errors.New("its answer says nothing of the promoted marker of group c")
		}
		return false, time.Time{}, nil
	}
	if err := k.Refresh(ctx); err == nil {
		t.Fatal("prometheus does not answer for the group yet")
	}
	if owner() != "atlas" {
		t.Errorf("atlas is the home and serves; the placement says %q", owner())
	}
}

// A host says whether the group's copies run on it, while its marker is there.
func TestTheViewSaysWhetherAPromotedGroupsCopiesRun(t *testing.T) {
	ctx := context.Background()
	m := loadTwo(t)
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	run, derr := true, error(nil)
	var asked []string
	k := &Keeper{Self: "atlas", Manifest: m, Home: t.TempDir(), DB: db, Copies: func(_ context.Context, g string) (bool, error) { asked = append(asked, g); return run, derr }}
	os.MkdirAll(filepath.Join(k.Home, "docker/failover"), 0o755)
	os.WriteFile(filepath.Join(k.Home, "docker/failover/PROMOTED-C"), nil, 0o644)
	for _, c := range []struct {
		run  bool
		err  error
		want string
	}{{true, nil, CopiesRun}, {false, nil, CopiesStopped}, {false, errors.New("docker is not answering"), CopiesUnknown}} {
		run, derr = c.run, c.err
		v, err := k.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, gm := range v.Markers {
			if want := map[string]string{"c": c.want}[gm.Group]; gm.Copies != want {
				t.Errorf("group %s: %q, want %q", gm.Group, gm.Copies, want)
			}
		}
	}
	if len(asked) != 3 {
		t.Errorf("only the group whose marker is here is looked at: %v", asked)
	}
}
