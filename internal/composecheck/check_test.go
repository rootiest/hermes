// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestImageTag(t *testing.T) {
	for img, want := range map[string]string{
		"couchdb:3.5.3":                "",
		"ghcr.io/x/y:v1.2.3-alpine":    "",
		"postgres:16":                  "warn",
		"postgres:16-alpine":           "warn",
		"gitea/gitea:1.24":             "warn",
		"vaultwarden/server:latest":    "error",
		"neosmemo/memos:stable":        "error",
		"redis":                        "error",
		"localhost:5000/app":           "error",
		"git.rootiest.dev/x/hub:main":  "",
		"x/y@sha256:abc":               "",
		"${IMAGE:-x/y:latest}":         "",
		"portainer/portainer-ce:lts":   "error",
		"registry.example:5000/app:v2": "warn",
	} {
		if got, _ := imageTag(img); got != want {
			t.Errorf("imageTag(%q) = %q, want %q", img, got, want)
		}
	}
}

func TestPublishes(t *testing.T) {
	for _, c := range []struct {
		in   any
		port int
		all  bool
	}{
		{"80:80", 80, true},
		{"0.0.0.0:443:443/tcp", 443, true},
		{"127.0.0.1:8080:80", 8080, false},
		{"100.1.2.3:5001:5001", 5001, false},
		{"3000", 0, true},
		{8080, 0, true},
		{"${PORT}:80", 0, false},
		{map[string]any{"target": 80, "published": 8080}, 8080, true},
		{map[string]any{"target": 80, "published": 8080, "host_ip": "127.0.0.1"}, 8080, false},
	} {
		if p, all := publishes(c.in); p != c.port || all != c.all {
			t.Errorf("publishes(%v) = %d, %v; want %d, %v", c.in, p, all, c.port, c.all)
		}
	}
}

func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestCheck(t *testing.T) {
	home := t.TempDir()
	d := filepath.Join(home, "docker")
	write(t, filepath.Join(d, "good", "compose.yaml"), `# Good (manifest service good).
name: good
services:
  app:
    image: couchdb:3.5.3
    container_name: good
    restart: unless-stopped
    healthcheck: {test: [CMD, "true"]}
    environment:
      DB_PASSWORD: ${DB_PASSWORD}
      PUBLIC_URL: https://x
    volumes: [./data:/data]
    ports: ["127.0.0.1:8080:80"]
`, 0o644)
	write(t, filepath.Join(d, "good", ".env"), "DB_PASSWORD=x\n", 0o600)
	write(t, filepath.Join(d, "good", ".bak", "compose.yaml.20261103"), "x", 0o644)
	write(t, filepath.Join(d, "bad", "compose.yaml"), `version: "3"
services:
  web:
    image: nginx:latest
    restart: always
    logging: {driver: none}
    environment: [API_TOKEN=abc, OAUTH_TOKENURL=https://x]
    volumes: [/home/rootiest/x:/x, data:/data]
    ports: ["80:80", "8080:80"]
volumes:
  data:
`, 0o644)
	write(t, filepath.Join(d, "bad", "docker-compose.yml"), "services: {}\n", 0o644)
	write(t, filepath.Join(d, "bad", "compose.yaml.bak"), "x", 0o644)
	write(t, filepath.Join(d, "bad", "compose.yaml.pre-upgrade"), "x", 0o644)
	write(t, filepath.Join(d, "bad", ".env.pre-admin"), "x", 0o644)
	write(t, filepath.Join(d, "good", ".pre-commit-config.yaml"), "x", 0o644)
	write(t, filepath.Join(d, "bad", ".env"), "x", 0o644)
	write(t, filepath.Join(d, "bad", "stack.env"), "x", 0o600)
	write(t, filepath.Join(d, "Undeclared", "compose.yaml"), "name: Undeclared\nservices: {}\n", 0o644)
	write(t, filepath.Join(d, "restic", "job.env"), "x", 0o600)
	write(t, filepath.Join(d, "stray", "notes.txt"), "x", 0o644)
	write(t, filepath.Join(d, "loose.sh"), "x", 0o644)
	write(t, filepath.Join(d, ".retired", "old", "compose.yaml"), "x", 0o644)
	daemon := filepath.Join(home, "daemon.json")
	write(t, daemon, `{"log-driver":"journald"}`, 0o644)

	m := &manifest.Manifest{
		Hosts: map[string]manifest.Host{"h": {RAMMB: 2048, SupportDirs: []string{"restic"}}},
		Services: map[string]manifest.Service{
			"good":  {Compose: "docker/good", Home: "h"},
			"bad":   {Compose: "docker/bad", Home: "h", PublicPorts: []int{80}},
			"other": {Compose: "apps/other", Home: "h", ComposeExceptions: []manifest.ComposeException{{Rule: "S6", Reason: "r"}}},
		},
	}
	got, err := Check(Options{Home: home, Host: "h", Manifest: m, DaemonJSON: daemon})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, f := range got {
		keys = append(keys, f.Rule+" "+f.Project+"/"+f.Service)
		if strings.Contains(f.Detail, "abc") {
			t.Errorf("a finding prints a value: %+v", f)
		}
	}
	want := []string{
		"C1 apps/other/", "C3 loose.sh/", "C3 stray/", "C4 Undeclared/", "C2 Undeclared/",
		"C5 bad/", "F1 bad/", "F2 bad/", "F4 bad/", "K2 bad/", "S1 bad/web", "S2 bad/web", "K1 bad/web", "D2 bad/web", "N2 bad/web",
		"F3 bad/", "S3 bad/web", "S4 bad/web", "S5 bad/web", "S6 bad/web", "D3 bad/",
		"H1 host/log-driver", "H1 host/live-restore", "S6 good/app",
	}
	for _, w := range want {
		if !slices.Contains(keys, w) {
			t.Errorf("missing finding %s", w)
		}
	}
	for _, k := range keys {
		if strings.HasPrefix(k, "C5 good") || strings.HasPrefix(k, "F") && strings.Contains(k, " good/") || strings.HasPrefix(k, "C3 restic") ||
			strings.HasPrefix(k, "C3 .retired") || strings.HasPrefix(k, "K2 good") {
			t.Errorf("unexpected finding %s", k)
		}
	}
	for _, f := range got {
		if f.Rule == "C5" && f.Project == "bad" && (!strings.Contains(f.Detail, "compose.yaml.pre-upgrade") || !strings.Contains(f.Detail, ".env.pre-admin")) {
			t.Errorf("C5 misses the .pre- copies: %s", f.Detail)
		}
		if f.Rule == "K2" && strings.Contains(f.Detail, ".env.pre-admin") && !strings.Contains(f.Detail, "mode") {
			t.Errorf("an env copy is reported as an extra env file, not a backup: %s", f.Detail)
		}
	}
	modeFound := false
	for _, f := range got {
		modeFound = modeFound || f.Rule == "K2" && strings.HasPrefix(f.Detail, ".env.pre-admin is mode")
	}
	if !modeFound {
		t.Error("an env copy readable by others is not reported")
	}
	n2 := 0
	for _, f := range got {
		if f.Rule == "N2" {
			n2++
		}
		if f.Rule == "K1" && strings.Contains(f.Detail, "TOKENURL") {
			t.Errorf("K1 flags a URL key: %s", f.Detail)
		}
	}
	if n2 != 1 {
		t.Errorf("N2: %d findings, want 1 (port 80 is public)", n2)
	}
	if got[0].Level != "error" || got[len(got)-1].Level != "warn" {
		t.Errorf("errors do not sort first")
	}

	m.Hosts["h"] = manifest.Host{RAMMB: 2048, SupportDirs: []string{"restic"},
		ComposeExceptions: []manifest.ComposeException{{Rule: "S6", Reason: "r"}, {Rule: "H1", Service: "log-driver", Reason: "r"}}}
	got, _ = Check(Options{Home: home, Host: "h", Manifest: m, DaemonJSON: daemon})
	var h1 []string
	for _, f := range got {
		if f.Rule == "H1" {
			h1 = append(h1, f.Service)
		}
	}
	if !slices.Equal(h1, []string{"live-restore"}) {
		t.Errorf("H1 with log-driver excused: %v, want [live-restore]", h1)
	}
	m.Services["bad"] = manifest.Service{Compose: "docker/bad", Home: "h", PublicPorts: []int{80},
		ComposeExceptions: []manifest.ComposeException{{Rule: "S2", Service: "web", Reason: "r"}, {Rule: "D3", Reason: "r"}}}
	got, _ = Check(Options{Home: home, Host: "h", Manifest: m, Dirs: []string{filepath.Join(d, "bad")}})
	for _, f := range got {
		switch f.Rule {
		case "S6", "S2", "D3":
			t.Errorf("excused finding reported: %+v", f)
		case "C3", "H1", "C1":
			t.Errorf("host-wide rule run for a single folder: %+v", f)
		}
	}
}

// D3 judges what the services mount once the files are merged by container path, not what the files declare.
func TestNamedVolumesMounted(t *testing.T) {
	home := t.TempDir()
	d := filepath.Join(home, "docker")
	head := "# x (manifest service %s).\nname: %s\n"
	// Upstream's file mounts named volumes; the override points both paths at folders (LibreChat, Kutt).
	write(t, filepath.Join(d, "moved", "compose.yaml"), fmt.Sprintf(head, "moved", "moved")+`include:
  - path: [upstream.yml, compose.override.yaml]
`, 0o644)
	write(t, filepath.Join(d, "moved", "upstream.yml"), `services:
  api:
    volumes: [./logs:/app/logs, appdata:/app/data]
  db:
    volumes:
      - {type: volume, source: pgdata, target: /var/lib/postgresql/data}
volumes:
  appdata:
  pgdata:
`, 0o644)
	write(t, filepath.Join(d, "moved", "compose.override.yaml"), `services:
  api:
    volumes: [./app-data:/app/data]
  db:
    volumes: [./pgdata:/var/lib/postgresql/data]
`, 0o644)
	// One path moved, one still a named volume; a !override list replaces the earlier one whole.
	write(t, filepath.Join(d, "partial", "compose.yaml"), fmt.Sprintf(head, "partial", "partial")+`services:
  a:
    volumes: [cache:/cache, keep:/keep]
  b:
    volumes: [gone:/gone]
volumes: {cache: {}, keep: {}, gone: {}, unused: {}}
`, 0o644)
	write(t, filepath.Join(d, "partial", "compose.override.yaml"), `services:
  a:
    volumes: [./cache:/cache]
  b:
    volumes: !override [./other:/other]
`, 0o644)
	m := &manifest.Manifest{
		Hosts: map[string]manifest.Host{"h": {}},
		Services: map[string]manifest.Service{
			"moved":   {Compose: "docker/moved", Home: "h"},
			"partial": {Compose: "docker/partial", Home: "h"},
		},
	}
	got, err := Check(Options{Home: home, Host: "h", Manifest: m, DaemonJSON: filepath.Join(home, "none.json")})
	if err != nil {
		t.Fatal(err)
	}
	var d3 []string
	for _, f := range got {
		if f.Rule == "D3" {
			d3 = append(d3, f.Project+": "+f.Detail)
		}
	}
	want := []string{"partial: named volume keep (only throwaway caches may be named volumes)"}
	if !slices.Equal(d3, want) {
		t.Errorf("D3 findings = %q, want %q", d3, want)
	}
}
