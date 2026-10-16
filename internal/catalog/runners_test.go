// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func giteaDB(t *testing.T, rows ...[]any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitea.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE action_runner (name TEXT, last_online INTEGER, deleted INTEGER, is_disabled INTEGER, ephemeral INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO action_runner VALUES (?,?,?,?,?)`, r...); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestOfflineRunners(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) int64 { return now.Add(-d).Unix() }
	path := giteaDB(t,
		[]any{"fresh", ago(time.Minute), nil, 0, 0},
		[]any{"edge", ago(4*time.Minute + 50*time.Second), 0, 0, 0},
		[]any{"silent", ago(2 * time.Hour), nil, 0, 0},
		[]any{"also-silent", ago(10 * time.Minute), 0, 0, 0},
		[]any{"deleted", ago(48 * time.Hour), 1700000000, 0, 0},
		[]any{"disabled", ago(48 * time.Hour), nil, 1, 0},
		[]any{"ephemeral", ago(48 * time.Hour), nil, 0, 1},
	)
	got, err := OfflineRunners(context.Background(), path, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []Runner{{"also-silent", "2026-10-16 11:50"}, {"silent", "2026-10-16 10:00"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestOfflineRunnersErrorsOnAnUnreadableDatabase(t *testing.T) {
	if _, err := OfflineRunners(context.Background(), filepath.Join(t.TempDir(), "missing.db"), time.Now()); err == nil {
		t.Error("a missing database must be an error")
	}
	empty := filepath.Join(t.TempDir(), "empty.db")
	db, _ := sql.Open("sqlite", empty)
	db.Exec("CREATE TABLE other (x)")
	db.Close()
	if _, err := OfflineRunners(context.Background(), empty, time.Now()); err == nil {
		t.Error("a database without the runner table must be an error")
	}
}

func TestCachedOfflineRunnersReadsOncePerMinute(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	path := giteaDB(t, []any{"silent", now.Add(-time.Hour).Unix(), nil, 0, 0})
	runnerCache.path = "" // reset the package cache
	if got := cachedOfflineRunners(context.Background(), path, now); len(got) != 1 {
		t.Fatalf("first read: %+v", got)
	}
	db, _ := sql.Open("sqlite", path)
	db.Exec("DELETE FROM action_runner")
	db.Close()
	if got := cachedOfflineRunners(context.Background(), path, now.Add(30*time.Second)); len(got) != 1 {
		t.Errorf("within a minute the cached answer is kept: %+v", got)
	}
	if got := cachedOfflineRunners(context.Background(), path, now.Add(61*time.Second)); len(got) != 0 {
		t.Errorf("after a minute it is read again: %+v", got)
	}
}

func TestCollectFindsRunnersOnlyWhereGiteaRuns(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	home := t.TempDir()
	dbDir := filepath.Join(home, "docker", "gitea")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db := giteaDB(t, []any{"silent", now.Add(-time.Hour).Unix(), nil, 0, 0})
	if err := os.Rename(db, filepath.Join(dbDir, "gitea.db")); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(strings.NewReader(`
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: witness}
services:
  gitea: {compose: docker/gitea, home: alpha, runner_db: docker/gitea/gitea.db}
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	opt := func() Options {
		runnerCache.path = ""
		return Options{Self: "alpha", Home: home, Manifest: m, Proc: t.TempDir(), Now: func() time.Time { return now }}
	}

	running := container("gitea", "gitea/gitea:28", "gitea", filepath.Join(home, "docker", "gitea"), "unless-stopped", nil)
	snap, err := Collect(context.Background(), fakeDocker(t, running), opt())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Runners) != 1 || snap.Runners[0].Name != "silent" || snap.Runners[0].LastOnline != "2026-10-16 11:00" {
		t.Errorf("runners: %+v", snap.Runners)
	}

	stopped := container("gitea", "gitea/gitea:28", "gitea", filepath.Join(home, "docker", "gitea"), "unless-stopped", nil)
	stopped["State"] = map[string]any{"Status": "exited", "StartedAt": "2026-10-16T01:02:03Z"}
	snap, err = Collect(context.Background(), fakeDocker(t, stopped), opt())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Runners) != 0 {
		t.Errorf("while Gitea is stopped its database is not read: %+v", snap.Runners)
	}
}
