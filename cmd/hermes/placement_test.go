// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/placement"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestPrintPlacement(t *testing.T) {
	now := time.Date(2026, 10, 19, 3, 0, 0, 0, time.UTC)
	v := &placement.View{Host: "hestia", TakenAt: now, Groups: []placement.Group{
		{Name: "a", Home: "atlas", Backups: []string{"heracles"}, Decider: "heracles", Owner: "heracles", Promoted: true, Epoch: 2, Since: now.Add(-time.Hour),
			Reason: "promoted: heracles has docker/standby/PROMOTED", Heard: now.Add(-7 * time.Minute), Stale: true,
			Services: []placement.Service{{ID: "gitea"}, {ID: "vw", Adopted: true}}},
		{Name: "b", Home: "heracles", Backups: []string{"atlas"}, Decider: "atlas", Reason: "atlas has not been heard from", Stale: true, Services: []placement.Service{}},
	}, Uncovered: []placement.Uncovered{{ID: "gitea-mcp", Candidate: "a"}}}
	var b bytes.Buffer
	printPlacement(&b, v)
	out := b.String()
	for _, want := range []string{
		"heracles (promoted)", "2026-10-19 02:00 UTC", "promoted: heracles has docker/standby/PROMOTED (last heard 7m0s ago)",
		"unknown", "atlas has not been heard from\n",
		"a: gitea; adopted: vw", "b: (no services named)", "uncovered: gitea-mcp (it would join group a",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

func TestHTTPPeerReadsTheMarker(t *testing.T) {
	answer := `{"host": "heracles", "marker": {"path": "p", "present": true}, "groups": []}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/placement" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	// the peer is asked on the API port; point a client at the test server whatever address it dials
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", u.Host)
	}}}
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"heracles": {Tailnet: "100.64.0.2"}},
		FailoverGroups: map[string]manifest.FailoverGroup{"a": {Home: "atlas", Backups: []string{"heracles"}}}}
	ask := httpPeer(m, c)
	// a peer from before group markers answers with its one marker: that is the group's
	if present, _, err := ask(context.Background(), "heracles", "a"); err != nil || !present {
		t.Errorf("present: %v %v", present, err)
	}
	// a peer that is the first backup of two groups answers with the marker of each: the one asked about is read
	answer = `{"host": "heracles", "marker": {"path": "p", "present": false}, "markers": [{"group": "a", "path": "p", "present": false}, {"group": "c", "path": "q", "present": true}], "groups": []}`
	if present, _, err := ask(context.Background(), "heracles", "c"); err != nil || !present {
		t.Errorf("group c: %v %v", present, err)
	}
	if present, _, err := ask(context.Background(), "heracles", "a"); err != nil || present {
		t.Errorf("group a: %v %v", present, err)
	}
	// ...but not for a host the manifest has as the first backup of two groups: its one marker is the first group's, and would be read as the second's
	two := &manifest.Manifest{Hosts: m.Hosts, FailoverGroups: map[string]manifest.FailoverGroup{
		"a": {Home: "atlas", Backups: []string{"heracles"}}, "c": {Home: "prometheus", Backups: []string{"heracles"}}, "d": {Home: "atlas", Backups: []string{"heracles"}, Drill: true}}}
	answer = `{"host": "heracles", "marker": {"path": "p", "present": true}, "groups": []}`
	if _, _, err := httpPeer(two, c)(context.Background(), "heracles", "c"); err == nil {
		t.Error("an old peer that backs up two groups was read for one of them")
	}
	one := &manifest.Manifest{Hosts: m.Hosts, FailoverGroups: map[string]manifest.FailoverGroup{
		"a": {Home: "atlas", Backups: []string{"heracles"}}, "d": {Home: "atlas", Backups: []string{"heracles"}, Drill: true}}} // a drill group does not count
	if present, _, err := httpPeer(one, c)(context.Background(), "heracles", "a"); err != nil || !present {
		t.Errorf("an old peer that backs up one group (and a drill group) is read as it always was: %v %v", present, err)
	}
	for _, bad := range []string{`{"host": "heracles", "groups": []}`, `{"host": "atlas", "marker": {"present": true}}`, `nope`,
		`{"host": "heracles", "markers": [{"group": "a", "present": true}], "groups": []}`} { // the last: its markers say nothing of group c
		answer = bad
		if _, _, err := ask(context.Background(), "heracles", "c"); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}

func TestPlacementCommand(t *testing.T) {
	dir := t.TempDir()
	mp := filepath.Join(dir, "manifest.yaml")
	os.WriteFile(mp, []byte(`
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: m-rev}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
`), 0o644)
	sp := filepath.Join(dir, "state.db")
	var out, errb bytes.Buffer
	if code := run([]string{"placement", "--manifest", mp, "--host", "atlas", "--state", sp}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "has not recorded a placement yet") {
		t.Errorf("no state yet: %d %s", code, errb.String())
	}
	db, err := state.Open(sp)
	if err != nil {
		t.Fatal(err)
	}
	db.SetGroupMarker(context.Background(), state.GroupMarker{Group: "a", Seen: time.Now()})
	db.SetPlacement(context.Background(), state.Placement{Group: "a", Owner: "atlas", Epoch: 1, Since: time.Now()})
	db.Close()
	out.Reset()
	errb.Reset()
	if code := run([]string{"placement", "--manifest", mp, "--host", "atlas", "--state", sp}, &out, &errb); code != 0 ||
		!strings.Contains(out.String(), "at home: heracles has no m") || !strings.Contains(out.String(), "a: gitea") {
		t.Errorf("%d %s %s", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run([]string{"placement", "--json", "--manifest", mp, "--host", "atlas", "--state", sp}, &out, &errb); code != 0 ||
		!strings.Contains(out.String(), `"owner": "atlas"`) || !strings.Contains(out.String(), `"path": "m-rev"`) {
		t.Errorf("json: %d %s", code, out.String())
	}
}
