// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func catalogTestManifest() *manifest.Manifest {
	edge := func(hosts ...string) *manifest.Edge { return &manifest.Edge{Hostnames: hosts} }
	return &manifest.Manifest{
		Hosts: map[string]manifest.Host{"heracles": {}, "atlas": {}},
		Services: map[string]manifest.Service{
			"kutt":      {Compose: "docker/kutt", Home: "atlas", Edge: edge("url.example", "rootiest.link")},
			"ntfy":      {Compose: "docker/ntfy", Live: []string{"atlas", "heracles"}, Edge: edge("ntfy.example", "molly.example")},
			"hub":       {Compose: "docker/hub", Live: []string{"atlas", "heracles"}, Edge: edge("status.example", "support.example")},
			"mosquitto": {Compose: "docker/mosquitto", Home: "iolaus"},
			"drill":     {Compose: "docker/drill", Home: "atlas", Edge: edge("drill.example")},
			"web":       {Compose: "docker/web", Home: "atlas", Edge: edge("new.example")},
		},
		StatusPage: &manifest.StatusPage{Hosts: []string{"heracles", "atlas"}},
	}
}

func TestCatalogDrift(t *testing.T) {
	raw := `{"services": [
	  {"id": "kutt", "service": "kutt", "host": "rootiest.link"},
	  {"id": "ntfy", "service": "ntfy", "host": "ntfy.example"},
	  {"id": "molly", "service": "ntfy", "host": "molly.example"},
	  {"id": "status", "service": "hub", "host": "status.example"},
	  {"id": "support-mail", "service": "hub", "host": "support.example"},
	  {"id": "broker", "service": "mosquitto", "host": "iolaus broker", "tcp": ["10.0.0.1:1883"]},
	  {"id": "moved", "service": "web", "host": "old.example"},
	  {"id": "gone", "service": "gone", "host": "gone.example"},
	  {"id": "bare", "host": "bare.example"},
	  {"id": "home", "hermes": false, "host": "home.example"}
	]}`
	ds, err := catalogDrift([]byte(raw), catalogTestManifest())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]catalog.Drift{}
	for _, d := range ds {
		got[d.Code] = d
	}
	for code, sev := range map[string]catalog.Severity{"catalog:moved": catalog.Warn, "catalog:gone": catalog.Warn, "catalog:bare": catalog.Warn, "catalog:drill": catalog.Info} {
		if d, ok := got[code]; !ok || d.Severity != sev {
			t.Errorf("%s: %+v, want severity %s", code, d, sev)
		}
	}
	if len(ds) != 4 {
		t.Errorf("want 4 findings, got %+v", ds)
	}
	if d := got["catalog:moved"]; !strings.Contains(d.Message, "old.example") || !strings.Contains(d.Message, "new.example") || d.Service != "web" {
		t.Errorf("moved: %+v", d)
	}
	if _, err := catalogDrift([]byte("{"), catalogTestManifest()); err == nil {
		t.Error("a catalog that is not JSON must be an error")
	}
}

func TestHubCatalogPath(t *testing.T) {
	home := t.TempDir()
	m := catalogTestManifest()
	if p := hubCatalogPath(m, "heracles", home); p != "" {
		t.Fatalf("no catalog file yet: %q", p)
	}
	if err := os.MkdirAll(filepath.Join(home, "docker/hub"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "docker/hub/catalog.json")
	os.WriteFile(want, []byte("{}"), 0o644)
	if p := hubCatalogPath(m, "heracles", home); p != want {
		t.Fatalf("got %q, want %q", p, want)
	}
	m.StatusPage.Hosts = []string{"atlas"}
	if p := hubCatalogPath(m, "heracles", home); p != "" {
		t.Fatalf("a host that runs no status page: %q", p)
	}
	m.StatusPage = nil
	if p := hubCatalogPath(m, "atlas", home); p != "" {
		t.Fatalf("no status_page: %q", p)
	}
}

func TestCatalogWatch(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	var current []catalog.Drift
	var sent []string
	w := &catalogWatch{
		check: func() ([]catalog.Drift, error) { return current, nil },
		path:  filepath.Join(t.TempDir(), "catalog-check.json"), now: func() time.Time { return now },
		logf: t.Logf, notify: func(title, body string) { sent = append(sent, title+"\n"+body) }, self: "heracles",
	}
	warn := func(id string) catalog.Drift {
		return catalog.Drift{Severity: catalog.Warn, Code: "catalog:" + id, Message: id + " is off"}
	}

	// First run: what is there is the baseline.
	current = []catalog.Drift{warn("a"), {Severity: catalog.Info, Code: "catalog:drill", Message: "unlisted"}}
	w.once()
	if len(sent) != 0 || len(w.drift()) != 2 {
		t.Fatalf("baseline: sent %v, drift %+v", sent, w.drift())
	}
	// A new warning: one notice; a new info finding is never noticed.
	current = append(current, warn("b"), catalog.Drift{Severity: catalog.Info, Code: "catalog:other", Message: "unlisted"})
	w.once()
	if len(sent) != 1 || !strings.Contains(sent[0], "catalog:b: b is off") || strings.Contains(sent[0], "catalog:a") || strings.Contains(sent[0], "other") {
		t.Fatalf("notice: %q", sent)
	}
	// Another the same day waits for the next day.
	current = append(current, warn("c"))
	now = now.Add(time.Hour)
	w.once()
	if len(sent) != 1 {
		t.Fatalf("a second notice the same day: %v", sent)
	}
	now = now.Add(24 * time.Hour)
	w.once()
	if len(sent) != 2 {
		t.Fatalf("the waiting warning was not sent: %v", sent)
	}
	// A restart does not tell again.
	w2 := &catalogWatch{check: w.check, path: w.path, now: w.now, logf: w.logf, notify: w.notify, self: w.self}
	w2.once()
	if len(sent) != 2 {
		t.Fatalf("a restart notified again: %v", sent)
	}
	// A failed read keeps the last findings.
	w.check = func() ([]catalog.Drift, error) { return nil, os.ErrNotExist }
	w.once()
	if len(w.drift()) != len(current) {
		t.Fatalf("a failed read dropped the findings: %+v", w.drift())
	}
}
