// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type standbyFakeDocker struct {
	images []dockeract.Image
	nets   []dockeract.Network
}

func (f standbyFakeDocker) Images(context.Context) ([]dockeract.Image, error)     { return f.images, nil }
func (f standbyFakeDocker) Networks(context.Context) ([]dockeract.Network, error) { return f.nets, nil }
func (f standbyFakeDocker) RootDir(context.Context) (string, error)               { return "/var/lib/docker", nil }

type standbyFakeInfo struct{ dir bool }

func (standbyFakeInfo) Name() string       { return "" }
func (standbyFakeInfo) Size() int64        { return 0 }
func (standbyFakeInfo) Mode() fs.FileMode  { return 0 }
func (standbyFakeInfo) ModTime() time.Time { return time.Time{} }
func (i standbyFakeInfo) IsDir() bool      { return i.dir }
func (standbyFakeInfo) Sys() any           { return nil }

func TestCheckStandbyJudgesEveryReplicaPartByItself(t *testing.T) {
	const y = `
version: 1
hosts:
  prometheus: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  c: {home: prometheus, backups: [heracles], marker: docker/failover/PROMOTED-C}
services:
  gitea:
    compose: docker/gitea
    home: prometheus
    fallbacks: [heracles]
    failover: c
    data:
      - {path: docker/gitea/data/gitea/gitea.db, kind: sqlite}
      - {path: docker/gitea/data, kind: files, exclude: ["gitea/gitea.db*"]}
    replica: {mode: on, install: true, schedule: "every 10m"}
`
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	now := time.Now().UTC()

	setupChecker := func(t *testing.T, runs ...state.ReplicaRun) standby.Report {
		t.Helper()
		db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, r := range runs {
			if _, err := db.RecordReplicaRun(context.Background(), r); err != nil {
				t.Fatal(err)
			}
		}
		c := standbyChecker(m, "c", "heracles", home, db)
		c.Now = func() time.Time { return now }
		c.Docker = standbyFakeDocker{
			images: []dockeract.Image{{ID: "sha256:g1", Tags: []string{"gitea/gitea:28"}}},
			nets:   []dockeract.Network{{Name: "caddy_net"}},
		}
		c.Compose = func(context.Context, string) (standby.Compose, error) {
			return standby.Compose{
				Project:  "gitea",
				Networks: map[string]standby.ComposeNetwork{"caddy_net": {Name: "caddy_net", External: true}},
				Services: map[string]standby.ComposeService{"gitea": {Image: "gitea/gitea:28", Networks: []string{"caddy_net"}}},
			}, nil
		}
		c.Stat = func(p string) (fs.FileInfo, error) {
			if p == filepath.Join(home, "docker/gitea") {
				return standbyFakeInfo{dir: true}, nil
			}
			return nil, os.ErrNotExist
		}
		c.FreeBytes = func(string) (uint64, error) { return 40 << 30, nil }
		c.Crontab = func() (string, error) { return "", nil }
		c.HomeImages = nil
		c.HomeCompose = nil
		rep, err := c.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}

	run := func(subject, verdict string, ago time.Duration) state.ReplicaRun {
		at := now.Add(-ago)
		kind := manifest.KindSQLite
		if strings.HasSuffix(subject, "/") {
			kind = manifest.KindFiles
		}
		return state.ReplicaRun{Service: "gitea", Subject: subject, Kind: kind, Started: at, Finished: at, Verdict: verdict}
	}

	t.Run("stale database beside fresh tree fails naming the database", func(t *testing.T) {
		rep := setupChecker(t,
			run("gitea.db", state.VerdictInstalled, 2*time.Hour),
			run("data/", state.VerdictInstalled, 2*time.Minute),
		)
		if rep.Ready() {
			t.Fatalf("expected failure when gitea.db is stale, got ready:\n%s", rep.Summary())
		}
		probs := strings.Join(rep.Problems(), "\n")
		if !strings.Contains(probs, "gitea.db") {
			t.Errorf("failure must name gitea.db: %s", probs)
		}
	})

	t.Run("database with no record at all beside fresh tree fails naming the database", func(t *testing.T) {
		rep := setupChecker(t,
			run("data/", state.VerdictInstalled, 2*time.Minute),
		)
		if rep.Ready() {
			t.Fatalf("expected failure when gitea.db has no record, got ready:\n%s", rep.Summary())
		}
		probs := strings.Join(rep.Problems(), "\n")
		if !strings.Contains(probs, "gitea.db") {
			t.Errorf("failure must name gitea.db: %s", probs)
		}
	})

	t.Run("stale tree beside fresh database fails naming the tree", func(t *testing.T) {
		rep := setupChecker(t,
			run("gitea.db", state.VerdictInstalled, 2*time.Minute),
			run("data/", state.VerdictInstalled, 2*time.Hour),
		)
		if rep.Ready() {
			t.Fatalf("expected failure when data/ is stale, got ready:\n%s", rep.Summary())
		}
		probs := strings.Join(rep.Problems(), "\n")
		if !strings.Contains(probs, "data/") {
			t.Errorf("failure must name data/: %s", probs)
		}
	})

	t.Run("both parts fresh passes", func(t *testing.T) {
		rep := setupChecker(t,
			run("gitea.db", state.VerdictInstalled, 2*time.Minute),
			run("data/", state.VerdictInstalled, 2*time.Minute),
		)
		if !rep.Ready() {
			t.Fatalf("expected ready when both parts are fresh:\n%s", rep.Summary())
		}
	})

	t.Run("boltdb inside a files tree uses the tree record", func(t *testing.T) {
		s := m.Services["gitea"]
		s.Data = []manifest.Data{
			{Path: "docker/gitea/data/portainer.db", Kind: manifest.KindBoltDB},
			{Path: "docker/gitea/data", Kind: manifest.KindFiles},
		}
		m.Services["gitea"] = s
		rep := setupChecker(t,
			run("data/", state.VerdictInstalled, 2*time.Minute),
		)
		if !rep.Ready() {
			t.Fatalf("expected ready when files tree holding boltdb is fresh:\n%s", rep.Summary())
		}
	})
}
