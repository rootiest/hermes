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
