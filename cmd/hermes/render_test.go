// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
)

func TestRenderCatalogHidesUnmanagedUnlessAll(t *testing.T) {
	snap := &catalog.Snapshot{
		Host: catalog.HostFacts{Name: "gamma", Hostname: "g", CPUs: 6},
		Services: []catalog.Service{
			{ID: "git", Declared: true, Compose: true, Role: "owner", Containers: []catalog.Container{{Name: "gitea", State: "running", MemBytes: 300 << 20}}},
			{ID: "hassio_dns", Containers: []catalog.Container{{Name: "hassio_dns", State: "running"}}},
			{ID: "GITEA-ACTIONS-TASK-1", Containers: []catalog.Container{{Name: "x", State: "running", Ephemeral: true}}},
		},
	}
	var short, long bytes.Buffer
	renderCatalog(&short, snap, false)
	renderCatalog(&long, snap, true)
	if !strings.Contains(short.String(), "git") || !strings.Contains(short.String(), "300 MB") || strings.Contains(short.String(), "hassio_dns") {
		t.Errorf("default view:\n%s", short.String())
	}
	if !strings.Contains(long.String(), "hassio_dns") || strings.Contains(long.String(), "GITEA-ACTIONS") {
		t.Errorf("--all view must show unmanaged containers but never CI job containers:\n%s", long.String())
	}
}

func TestRenderDrift(t *testing.T) {
	var b bytes.Buffer
	renderDrift(&b, nil)
	if strings.TrimSpace(b.String()) != "no drift" {
		t.Errorf("got %q", b.String())
	}
	b.Reset()
	renderDrift(&b, []catalog.Drift{{Severity: catalog.Warn, Code: "public-bind", Service: "s", Container: "c", Message: "m"}})
	if !strings.Contains(b.String(), "WARN") || !strings.Contains(b.String(), "s/c") {
		t.Errorf("got %q", b.String())
	}
}

func TestDiffPages(t *testing.T) {
	same := map[string]string{"/": "ok\n", "/problems": "container a exited (code 1)\n", "/checks": "", "/vitals": "beat 100\nmem_avail_pct 37\nload 0.5 6\ndisk_used_pct 11\n"}
	near := map[string]string{"/": "ok\n", "/problems": "container a exited (code 1)\n", "/checks": "", "/vitals": "beat 160\nmem_avail_pct 39\nload 0.9 6\ndisk_used_pct 11\n"}
	if d := diffPages(same, near); len(d) != 0 {
		t.Errorf("clocks and small movements are not differences: %v", d)
	}
	far := map[string]string{"/": "unhealthy\n", "/problems": "container b exited (code 1)\n", "/checks": "x up\n", "/vitals": "beat 160\nmem_avail_pct 80\ntemp 40\ndisk_used_pct 11\n"}
	d := strings.Join(diffPages(same, far), "\n")
	for _, want := range []string{"/: old \"ok\", new \"unhealthy\"", "/problems: only in old: container a exited", "/problems: only in new: container b exited", "/checks: only in new: x up", "mem_avail_pct differs", "load only in old", "temp only in new"} {
		if !strings.Contains(d, want) {
			t.Errorf("missing %q in:\n%s", want, d)
		}
	}
}
