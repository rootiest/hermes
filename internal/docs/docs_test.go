// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package docs

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

const testManifest = `
version: 1
hosts:
  alpha:
    nickname: Alpha
    tailnet: 100.64.0.1
    public: 192.0.2.1
    ssh: [alpha-ssh]
    role: worker
    edge: true
    heartbeat_port: 8098
    promoted_marker: .promoted
    maintenance:
      prune: {mode: on, schedule: "daily 04:13"}
      ci-volumes: {schedule: "every 1h"}
    jobs:
      restic: {max_age: 8h}
    backups:
      - {id: web, report: restic/stage/reports/web.json, service: web}
  beta:
    nickname: Beta
    tailnet: 100.64.0.2
    role: witness
    edge: true
    promoted_marker: .promoted
  gamma:
    nickname: Gamma
    tailnet: 100.64.0.3
    role: standalone
    units: [tool.service]
  delta:
    nickname: Delta
    tailnet: 100.64.0.4
    role: standalone
    platform: haos
    heartbeat_port: 8098
services:
  web:
    name: Web | site
    compose: docker/web
    home: alpha
    fallbacks: [beta]
    failover: a
    criticality: high
    edge: {hostnames: [web.example.org]}
  proxy:
    name: Proxy
    compose: docker/proxy
    live: [alpha, beta]
    public_ports: [80, 443]
  cache:
    compose: docker/cache
    home: alpha
    fallbacks: [beta]
    failover: a
  tool:
    compose: docker/tool
    home: gamma
    failover: none
failover_groups:
  a: {home: alpha, backups: [beta]}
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

var signed = time.Date(2026, 10, 27, 17, 16, 35, 0, time.UTC)

const sha = "ffe218556ec9aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func host(name string, cpus, memMB int, services ...catalog.Service) api.HostEntry {
	at := signed
	return api.HostEntry{Name: name, AgeSeconds: 3, View: &catalog.View{Snapshot: &catalog.Snapshot{
		TakenAt: time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC),
		Host: catalog.HostFacts{Name: name, CPUs: cpus, MemTotalMB: memMB, MemAvailMB: 1234, DiskTotalGB: 66.6, DiskFreeGB: 20.1,
			Load: [3]float64{0.5, 0.4, 0.3}, UptimeSeconds: 99999, Kernel: "6.8.0", DockerVersion: "29.8.1", Hermes: "abc1234",
			ManifestSigned: &at, ManifestSHA256: sha},
		Services: services,
	}}}
}

func svc(id string, declared bool, cs ...catalog.Container) catalog.Service {
	return catalog.Service{ID: id, Declared: declared, Compose: declared, Dir: "/home/u/docker/" + id, Containers: cs}
}

func ctr(name, image string, ports ...catalog.Port) catalog.Container {
	now := time.Date(2026, 10, 27, 19, 0, 0, 0, time.UTC)
	return catalog.Container{Name: name, Image: image, State: "running", Restart: "unless-stopped", StartedAt: &now, MemBytes: 123456, Ports: ports}
}

// standby is a failover copy as a backup host keeps it: created, never started.
func standby(c catalog.Container) catalog.Container {
	c.State, c.StartedAt = "created", nil
	return c
}

func testFleet() []api.HostEntry {
	return []api.HostEntry{
		host("alpha", 3, 3400,
			svc("proxy", true, ctr("caddy", "caddy:2",
				catalog.Port{HostIP: "0.0.0.0", HostPort: 443, ContainerPort: 443, Proto: "tcp", Public: true},
				catalog.Port{HostIP: "::", HostPort: 443, ContainerPort: 443, Proto: "tcp", Public: true})),
			svc("web", true, ctr("web", "web:1.2", catalog.Port{HostIP: "100.64.0.1", HostPort: 8080, ContainerPort: 80, Proto: "tcp"})),
			svc("cache", true, ctr("cache", "valkey:8")),
			catalog.Service{ID: "GITEA-ACTIONS-TASK-1", Containers: []catalog.Container{{Name: "GITEA-ACTIONS-TASK-1", Image: "ci", Ephemeral: true}}}),
		host("beta", 2, 1950,
			svc("proxy", true, ctr("caddy", "caddy:2")),
			svc("cache", true, standby(ctr("cache", "valkey:8"))),
			svc("tool", true, ctr("tool-copy", "tool:latest"))),
		host("gamma", 4, 16000,
			svc("tool", true, ctr("tool", "tool:latest")),
			svc("stray", false, ctr("stray-1", "stray:3")),
			catalog.Service{ID: "lone", Containers: []catalog.Container{ctr("lone", "lone:1")}}),
	}
}

func TestRenderGolden(t *testing.T) {
	files, notes, err := Render(Input{Manifest: testMan(t), ManifestSHA256: sha, Fleet: testFleet()})
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Errorf("notes = %v, want none", notes)
	}
	for _, name := range Files {
		golden := filepath.Join("testdata", name)
		if *update {
			if err := os.WriteFile(golden, files[name], 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(golden)
		if err != nil {
			t.Fatal(err)
		}
		if string(files[name]) != string(want) {
			t.Errorf("%s differs from %s (go test ./internal/docs -update rewrites it):\n%s", name, golden, files[name])
		}
	}
}

// Two runs on the same estate write the same bytes, whatever the state, the fleet's order or the scan's time.
func TestRenderLeavesOutState(t *testing.T) {
	m := testMan(t)
	a, _, err := Render(Input{Manifest: m, ManifestSHA256: sha, Fleet: testFleet()})
	if err != nil {
		t.Fatal(err)
	}
	fl := testFleet()
	fl[0], fl[2] = fl[2], fl[0]
	for _, e := range fl {
		s := e.View.Snapshot
		s.TakenAt = s.TakenAt.Add(time.Hour)
		s.Host.MemAvailMB, s.Host.DiskFreeGB, s.Host.Load, s.Host.UptimeSeconds = 1, 1, [3]float64{9, 9, 9}, 1
		for i := range s.Services {
			for j := range s.Services[i].Containers {
				c := &s.Services[i].Containers[j]
				c.State, c.Health, c.MemBytes, c.StartedAt = "exited", "unhealthy", 1, nil
			}
		}
	}
	b, _, err := Render(Input{Manifest: m, ManifestSHA256: sha, Fleet: fl})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range Files {
		if string(a[name]) != string(b[name]) {
			t.Errorf("%s changed with state alone", name)
		}
	}
}

func TestRenderRefuses(t *testing.T) {
	m := testMan(t)
	later := signed.Add(time.Minute)
	cases := []struct {
		name   string
		change func([]api.HostEntry) []api.HostEntry
		local  string
		want   string
	}{
		{"a host missing", func(f []api.HostEntry) []api.HostEntry { return f[:2] }, sha, "gamma is not in the fleet view"},
		{"a host stale", func(f []api.HostEntry) []api.HostEntry { f[1].Stale, f[1].Error = true, "timeout"; return f }, sha, "beta did not answer (timeout)"},
		{"a host with no view", func(f []api.HostEntry) []api.HostEntry { f[2].View = nil; return f }, sha, "gamma did not answer (no view)"},
		{"a deploy under way", func(f []api.HostEntry) []api.HostEntry { f[1].View.Snapshot.Host.ManifestSigned = &later; return f }, sha, "signed at different times"},
		{"different manifests", func(f []api.HostEntry) []api.HostEntry { f[2].View.Snapshot.Host.ManifestSHA256 = "0123"; return f }, sha, "run different manifests"},
		{"not the deployed manifest", func(f []api.HostEntry) []api.HostEntry { return f }, "0123456789abcdef", "is not the one the hosts run"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files, _, err := Render(Input{Manifest: m, ManifestSHA256: c.local, Fleet: c.change(testFleet())})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one saying %q", err, c.want)
			}
			if files != nil {
				t.Error("files were returned with the error")
			}
		})
	}
}

// Hosts from before the hash was reported are taken to run the manifest read here, and the note says so.
func TestRenderNotesHostsWithoutHash(t *testing.T) {
	fl := testFleet()
	for _, e := range fl[:2] {
		e.View.Snapshot.Host.ManifestSHA256 = ""
	}
	_, notes, err := Render(Input{Manifest: testMan(t), ManifestSHA256: sha, Fleet: fl})
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "alpha, beta do not report") {
		t.Errorf("notes = %q", notes)
	}
}

// A parked standby container shows the image its compose file pins, then its own (hermes #350).
func TestImageCell(t *testing.T) {
	if got := imageCell(catalog.Container{Image: "gitea/gitea:28.5.0"}); got != "`gitea/gitea:28.5.0`" {
		t.Errorf("plain: %s", got)
	}
	got := imageCell(catalog.Container{Image: "gitea/gitea:28.5.0", ContainerImage: "gitea/gitea:28.3.0"})
	if got != "`gitea/gitea:28.5.0` (parked container: `gitea/gitea:28.3.0`)" {
		t.Errorf("parked: %s", got)
	}
}
