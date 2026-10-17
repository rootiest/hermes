// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func viewWith(drift ...catalog.Drift) *catalog.View {
	return &catalog.View{Snapshot: &catalog.Snapshot{TakenAt: time.Now()}, Drift: drift}
}

func TestFleetIconFindingsReadsEveryHostsDrift(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(viewWith(
			catalog.Drift{Severity: catalog.Warn, Code: "icon-stale", Service: "memos", Message: "memos is stale"},
			catalog.Drift{Severity: catalog.Warn, Code: "undeclared-service", Service: "x", Message: "not an icon"},
		))
	}))
	defer peer.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 500) }))
	defer down.Close()
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"w": {Tailnet: "100.64.0.9"}, "a": {Tailnet: "100.64.0.1"}, "b": {Tailnet: "100.64.0.2"}}}
	urls := map[string]string{"100.64.0.1": peer.URL, "100.64.0.2": down.URL}
	f := &api.Fleet{Self: "w", Manifest: m, PeerURL: func(h manifest.Host) string { return urls[h.Tailnet] },
		Local: func() *catalog.View {
			return viewWith(catalog.Drift{Severity: catalog.Error, Code: "icon-missing-upstream", Service: "hub", Message: "hub icon gone"})
		}}
	got, unreachable, err := iconFindingsOf(f)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, d := range got {
		lines = append(lines, d.Host+"|"+d.Service+"|"+d.Code)
	}
	if strings.Join(lines, ",") != "a|memos|icon-stale,w|hub|icon-missing-upstream" {
		t.Errorf("findings: %v (only icon-* codes, from this host and its peers)", lines)
	}
	if strings.Join(unreachable, ",") != "b" {
		t.Errorf("unreachable: %v", unreachable)
	}
	// A host that answered once and then fell silent still contributes what it last said, and is named.
	f.Local = func() *catalog.View { return nil }
	urls["100.64.0.2"] = peer.URL
	f.Collect(context.Background()) // b answers: its view is cached
	urls["100.64.0.2"] = down.URL
	got, unreachable, _ = iconFindingsOf(f)(context.Background())
	hosts := map[string]bool{}
	for _, d := range got {
		hosts[d.Host] = true
	}
	if !hosts["b"] || !strings.Contains(strings.Join(unreachable, ","), "b") || !strings.Contains(strings.Join(unreachable, ","), "w") {
		t.Errorf("last-known findings of a silent host, and the host that has not scanned, are named: %v %v", hosts, unreachable)
	}
}

func TestNtfyNotifierReadsTheEnvFileWhenSending(t *testing.T) {
	var auth, title, body, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		auth, title, body, path = r.Header.Get("Authorization"), r.Header.Get("Title"), string(b), r.URL.Path
	}))
	defer srv.Close()
	home := t.TempDir()
	send := ntfyNotifier(home, "docker/ntfy.env")
	if err := send(context.Background(), "t", "b"); err == nil {
		t.Error("a missing env file fails the send, not the start")
	}
	os.MkdirAll(filepath.Join(home, "docker"), 0o755)
	os.WriteFile(filepath.Join(home, "docker", "ntfy.env"), []byte("NTFY_URL="+srv.URL+"\nNTFY_TOPIC=alerts\nNTFY_TOKEN=tk_x\n"), 0o600)
	if err := send(context.Background(), "Icons need attention: 2", "the body"); err != nil {
		t.Fatal(err)
	}
	if path != "/alerts" || auth != "Bearer tk_x" || title != "Icons need attention: 2" || body != "the body" {
		t.Errorf("sent %q %q %q %q", path, auth, title, body)
	}
	// An absolute path is used as it is.
	abs := ntfyNotifier("/nonexistent-home", filepath.Join(home, "docker", "ntfy.env"))
	if err := abs(context.Background(), "t", "b"); err != nil {
		t.Errorf("absolute: %v", err)
	}
}

func TestWithoutALocalViewTheHostIsAskedThroughItsOwnAPI(t *testing.T) {
	self := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(viewWith(catalog.Drift{Severity: catalog.Warn, Code: "icon-stale", Service: "hub", Message: "m"}))
	}))
	defer self.Close()
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"w": {Tailnet: "100.64.0.9"}}}
	f := newFleet(m, "w", nil)
	f.PeerURL = func(manifest.Host) string { return self.URL }
	got, unreachable, err := iconFindingsOf(f)(context.Background())
	if err != nil || len(got) != 1 || got[0].Host != "w" || len(unreachable) != 0 {
		t.Errorf("the CLI path: %+v %v %v", got, unreachable, err)
	}
	if g := newFleet(m, "w", func() *catalog.View { return nil }); g.Self != "w" {
		t.Errorf("the daemon hands over its own view: %q", g.Self)
	}
}

func TestTheWitnessGetsTheDigestTaskFromItsNotifyBlock(t *testing.T) {
	y := `version: 1
hosts:
  w:
    tailnet: 100.64.0.9
    role: witness
    notify: {ntfy_env: docker/ntfy.env}
    maintenance:
      icon-digest: {mode: dry-run, schedule: "mon 08:00"}
  a: {tailnet: 100.64.0.1, role: worker, edge: true}
`
	dir := t.TempDir()
	mp := filepath.Join(dir, "m.yaml")
	os.WriteFile(mp, []byte(y), 0o600)
	m, err := manifest.Load(mp)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	ht, err := newHostTasks(m, "w", filepath.Join(dir, "state.db"), filepath.Join(dir, "no.sock"), nil, func(string, ...any) {})
	if err != nil || ht == nil || ht.Runner == nil || len(ht.Runner.Entries) != 1 || ht.Runner.Entries[0].Task.Name() != "icon-digest" {
		t.Fatalf("%v %v", ht, err)
	}
	ht.close()
}
