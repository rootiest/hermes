// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const testManifest = `
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: worker}
  beta:  {tailnet: 100.64.0.2, role: witness}
devices:
  laptop: {tailnet: 100.64.0.50}
services:
  svc: {compose: docker/svc, home: alpha}
`

func testMan(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(testManifest))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

type allowAll struct{}

func (allowAll) Identify(*http.Request) (Identity, bool) {
	return Identity{Name: "t", Kind: "device"}, true
}

type denyAll struct{}

func (denyAll) Identify(*http.Request) (Identity, bool) { return Identity{}, false }

func testSnapshot() *catalog.Snapshot {
	return &catalog.Snapshot{
		TakenAt: time.Now().UTC(),
		Host:    catalog.HostFacts{Name: "alpha", Hostname: "a", ManifestSHA256: "03df634437a5aefa0042fbcb"},
		Services: []catalog.Service{
			{ID: "svc", Declared: true, Compose: true, Containers: []catalog.Container{{Name: "svc", State: "running"}}},
			{ID: "hassio_dns", Containers: []catalog.Container{{Name: "hassio_dns", State: "running"}}},
			{ID: "GITEA-ACTIONS-1", Containers: []catalog.Container{{Name: "x", State: "running", Ephemeral: true}}},
		},
	}
}

func newServer(t *testing.T, auth Authorizer, scanned bool) *Server {
	t.Helper()
	m := testMan(t)
	w := &catalog.Watcher{Scan: func(context.Context) (*catalog.Snapshot, error) { return testSnapshot(), nil }, Manifest: m, Self: "alpha"}
	if scanned {
		if err := w.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{Self: "alpha", Manifest: m, Watcher: w, Auth: auth, Version: "test",
		Fleet: &Fleet{Self: "alpha", Manifest: m, Local: w.Latest}}
}

func get(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAllowlist(t *testing.T) {
	a := NewAllowlist(testMan(t))
	for remote, want := range map[string]bool{
		"100.64.0.1:5555": true, "100.64.0.2:1": true, "100.64.0.50:99": true,
		"100.64.0.99:1": false, "[::ffff:100.64.0.1]:1": true, "garbage": false,
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		if _, ok := a.Identify(r); ok != want {
			t.Errorf("%s: allowed = %v, want %v", remote, ok, want)
		}
	}
}

func TestUnknownCallersAreRefusedEverywhereButHealthz(t *testing.T) {
	s := newServer(t, denyAll{}, true)
	for _, p := range []string{"/v1/host", "/v1/services", "/v1/services/svc", "/v1/drift", "/v1/snapshot", "/v1/fleet", "/v1/events", "/v1/tasks", "/v1/placement"} {
		if rec := get(t, s, p); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", p, rec.Code)
		}
	}
	if rec := get(t, s, "/healthz"); rec.Code != http.StatusOK {
		t.Errorf("/healthz: %d, want 200 for anyone", rec.Code)
	}
}

func TestNothingScannedYet(t *testing.T) {
	s := newServer(t, allowAll{}, false)
	for _, p := range []string{"/healthz", "/v1/host", "/v1/services", "/v1/drift", "/v1/snapshot"} {
		if rec := get(t, s, p); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d, want 503", p, rec.Code)
		}
	}
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("bad JSON %q: %v", rec.Body.String(), err)
	}
	return v
}

func TestEndpoints(t *testing.T) {
	s := newServer(t, allowAll{}, true)

	if h := decode[catalog.HostFacts](t, get(t, s, "/v1/host")); h.Name != "alpha" {
		t.Errorf("host: %+v", h)
	}
	if got := decode[[]catalog.Service](t, get(t, s, "/v1/services")); len(got) != 1 || got[0].ID != "svc" {
		t.Errorf("default listing must hold Compose and declared services only: %+v", got)
	}
	if got := decode[[]catalog.Service](t, get(t, s, "/v1/services?all=1")); len(got) != 3 {
		t.Errorf("?all=1 lists everything: %d", len(got))
	}
	if rec := get(t, s, "/v1/services/svc"); rec.Code != 200 {
		t.Errorf("service: %d", rec.Code)
	}
	if rec := get(t, s, "/v1/services/nope"); rec.Code != 404 {
		t.Errorf("missing service: %d", rec.Code)
	}
	if got := decode[[]catalog.Drift](t, get(t, s, "/v1/drift")); got == nil {
		t.Error("drift must be an empty list, not null")
	}
	if v := decode[catalog.View](t, get(t, s, "/v1/snapshot")); v.Snapshot == nil || v.Snapshot.Host.Name != "alpha" {
		t.Errorf("snapshot: %+v", v)
	}
	rec := get(t, s, "/v1/host")
	if rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Errorf("headers: %v", rec.Header())
	}
	if rec := get(t, s, "/healthz"); !strings.Contains(rec.Body.String(), `"ok": true`) {
		t.Errorf("healthz: %s", rec.Body.String())
	}
	// the manifest in use, as deploy.sh and the installer print it
	if rec := get(t, s, "/healthz"); !strings.Contains(rec.Body.String(), `"manifest": "03df634437a5"`) {
		t.Errorf("healthz does not report the manifest: %s", rec.Body.String())
	}
}

func TestEventsStreamsAScanNotice(t *testing.T) {
	s := newServer(t, allowAll{}, true)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(resp.Body)
	var lines []string
	for len(lines) < 2 && sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) < 2 || lines[0] != "event: scan" || !strings.HasPrefix(lines[1], "data: {") {
		t.Fatalf("first event: %q", lines)
	}
	// A fresh scan produces another notice.
	if err := s.Watcher.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for sc.Scan() {
		if sc.Text() == "event: scan" {
			return
		}
	}
	t.Fatal("no second event after a rescan")
}

func TestFleet(t *testing.T) {
	m := testMan(t)
	peerUp := true
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !peerUp {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		snap := testSnapshot()
		snap.TakenAt = time.Now().Add(-10 * time.Second).UTC()
		snap.Host.Name = "beta"
		json.NewEncoder(w).Encode(catalog.View{Snapshot: snap, Drift: []catalog.Drift{}})
	}))
	defer peer.Close()
	local := &catalog.View{Snapshot: testSnapshot(), Drift: []catalog.Drift{}}
	f := &Fleet{Self: "alpha", Manifest: m, Local: func() *catalog.View { return local },
		PeerURL: func(manifest.Host) string { return peer.URL }}

	hosts := f.Collect(context.Background())
	if len(hosts) != 2 || hosts[0].Name != "alpha" || hosts[1].Name != "beta" {
		t.Fatalf("hosts: %+v", hosts)
	}
	if !hosts[0].Self || hosts[0].View == nil || hosts[0].Stale {
		t.Errorf("self: %+v", hosts[0])
	}
	if hosts[1].View == nil || hosts[1].Stale || hosts[1].Error != "" || hosts[1].AgeSeconds < 9 {
		t.Errorf("peer up: %+v", hosts[1])
	}

	peerUp = false
	hosts = f.Collect(context.Background())
	if !hosts[1].Stale || hosts[1].Error == "" || hosts[1].View == nil {
		t.Errorf("a peer that stops answering shows its last-known view, stale: %+v", hosts[1])
	}
}

func TestFleetPeerNeverSeen(t *testing.T) {
	m := testMan(t)
	f := &Fleet{Self: "alpha", Manifest: m, Local: func() *catalog.View { return nil }, Timeout: 200 * time.Millisecond,
		PeerURL: func(manifest.Host) string { return "http://127.0.0.1:1" }}
	hosts := f.Collect(context.Background())
	if hosts[0].Error != "no scan yet" || hosts[0].AgeSeconds != -1 {
		t.Errorf("self before the first scan: %+v", hosts[0])
	}
	if hosts[1].View != nil || !hosts[1].Stale || hosts[1].Error == "" {
		t.Errorf("an unreachable peer with no history: %+v", hosts[1])
	}
	if hosts[1].AgeSeconds != -1 {
		t.Errorf("a peer that never answered has no age, so -1 (0 would read as \"just now\"): %d", hosts[1].AgeSeconds)
	}
}

func TestTasksEndpoint(t *testing.T) {
	s := newServer(t, allowAll{}, true)
	rec := get(t, s, "/v1/tasks")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tasks": []`) || !strings.Contains(rec.Body.String(), `"kill_switch": false`) {
		t.Errorf("a host with no tasks answers an empty list: %d %s", rec.Code, rec.Body.String())
	}
	s.Tasks = func(context.Context) (any, error) {
		return map[string]any{"kill_switch": true, "tasks": []map[string]string{{"name": "selftest"}}}, nil
	}
	rec = get(t, s, "/v1/tasks")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"selftest"`) || !strings.Contains(rec.Body.String(), `"kill_switch": true`) {
		t.Errorf("tasks: %d %s", rec.Code, rec.Body.String())
	}
	s.Tasks = func(context.Context) (any, error) { return nil, errors.New("state database locked") }
	if rec = get(t, s, "/v1/tasks"); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "state database locked") {
		t.Errorf("an error from the status source: %d %s", rec.Code, rec.Body.String())
	}
}

func TestIconsEndpoint(t *testing.T) {
	s := newServer(t, allowAll{}, true)
	rec := get(t, s, "/v1/icons")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"targets": []`) || !strings.Contains(rec.Body.String(), `"findings": []`) {
		t.Errorf("a host that tracks no icons answers an empty report: %d %s", rec.Code, rec.Body.String())
	}
	s.Icons = func() any {
		return map[string]any{"host": "a", "targets": []map[string]string{{"service": "vault", "state": "stale"}}, "findings": []any{}}
	}
	rec = get(t, s, "/v1/icons")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"vault"`) || !strings.Contains(rec.Body.String(), `"stale"`) {
		t.Errorf("icons: %d %s", rec.Code, rec.Body.String())
	}
	s2 := newServer(t, denyAll{}, true)
	if rec = get(t, s2, "/v1/icons"); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Errorf("icons need the same identity as the rest of the API: %d", rec.Code)
	}
}

func TestPlacementEndpoint(t *testing.T) {
	s := newServer(t, allowAll{}, true)
	rec := get(t, s, "/v1/placement")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"groups": []`) {
		t.Errorf("a host with no groups answers an empty list: %d %s", rec.Code, rec.Body.String())
	}
	s.Placement = func(context.Context) (any, error) {
		return map[string]any{"groups": []map[string]string{{"name": "a", "owner": "heracles"}}}, nil
	}
	if rec = get(t, s, "/v1/placement"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"owner": "heracles"`) {
		t.Errorf("placement: %d %s", rec.Code, rec.Body.String())
	}
	s.Placement = func(context.Context) (any, error) { return nil, errors.New("state database locked") }
	if rec = get(t, s, "/v1/placement"); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "state database locked") {
		t.Errorf("an error: %d %s", rec.Code, rec.Body.String())
	}
}

func TestFleetLeavesOutHostsWithNoAPI(t *testing.T) {
	m := testMan(t)
	h := m.Hosts["beta"]
	h.Platform = manifest.PlatformHAOS
	m.Hosts["beta"] = h
	asked := false
	f := &Fleet{Self: "alpha", Manifest: m, Local: func() *catalog.View { return nil },
		PeerURL: func(manifest.Host) string { asked = true; return "http://127.0.0.1:1" }}
	hosts := f.Collect(context.Background())
	if len(hosts) != 1 || hosts[0].Name != "alpha" || asked {
		t.Errorf("hosts %+v, asked %v: want alpha alone and nobody asked", hosts, asked)
	}
}
