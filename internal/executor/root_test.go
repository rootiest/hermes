// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package executor

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/jobs"
)

// localRoot runs the helper's script with sh here, the mounts' container paths replaced by their host paths.
type localRoot struct {
	scripts []string
	mounts  [][]Mount
}

func (l *localRoot) Run(ctx context.Context, mounts []Mount, script string) error {
	l.scripts, l.mounts = append(l.scripts, script), append(l.mounts, mounts)
	for _, m := range mounts {
		script = strings.ReplaceAll(script, m.Container+"/", m.Host+"/")
		script = strings.ReplaceAll(script, "cd "+m.Container+";", "cd "+m.Host+";")
	}
	out, err := exec.CommandContext(ctx, "sh", "-c", script).CombinedOutput()
	if err != nil {
		return &exec.ExitError{Stderr: out}
	}
	return nil
}

func tarNames(t *testing.T, p string) []string {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, strings.TrimSuffix(h.Name, "/"))
	}
	sort.Strings(names)
	return names
}

func TestBackupData(t *testing.T) {
	home := t.TempDir()
	for _, f := range []string{"docker/gitea/data/gitea/gitea.db", "docker/gitea/data/gitea/gitea.db-wal", "docker/memos/data/m.db", "docker/kutt/data/custom/x.css"} {
		os.MkdirAll(filepath.Join(home, filepath.Dir(f)), 0o755)
		os.WriteFile(filepath.Join(home, f), []byte(f), 0o644)
	}
	lr := &localRoot{}
	s := &Steps{Home: home, Root: lr}
	archive := filepath.Join(t.TempDir(), "failback-a", "before.tgz")
	step := s.BackupData([]string{"docker/gitea/data/gitea/gitea.db", "docker/kutt/data/custom", "docker/opengist/data"}, archive)
	for i := 0; i < 2; i++ { // safe to run again
		if err := step.Do(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	got := strings.Join(tarNames(t, archive), ",")
	if got != "docker/gitea/data/gitea/gitea.db,docker/gitea/data/gitea/gitea.db-wal,docker/kutt/data/custom,docker/kutt/data/custom/x.css" {
		t.Errorf("the database with its -wal, the folder, and nothing for a path that is not there: %s", got)
	}
	if m := lr.mounts[0]; len(m) != 2 || !m[0].ReadOnly || m[0].Host != home || m[1].ReadOnly {
		t.Errorf("the home is read-only, the backup folder is not: %+v", m)
	}
	if _, err := os.Stat(archive + ".tmp"); err == nil {
		t.Error("no .tmp left")
	}
	if err := s.BackupData([]string{"docker/none"}, archive).Do(context.Background()); err == nil {
		t.Error("nothing to back up is an error, not an empty archive")
	}
	for _, bad := range []string{"/etc", "../x", "docker/../../x"} {
		if err := s.BackupData([]string{bad}, archive).Do(context.Background()); err == nil {
			t.Errorf("%s: refused", bad)
		}
	}
	if err := s.BackupData([]string{"it's"}, filepath.Join(t.TempDir(), "q.tgz")).Do(context.Background()); err == nil || strings.Contains(lr.scripts[len(lr.scripts)-1], "it's ") {
		t.Errorf("quoted: %v", err)
	}
}

func TestPauseAndResumeAJob(t *testing.T) {
	data := t.TempDir()
	s := &Steps{}
	ctx := context.Background()
	p := s.PauseJob(data, "standby-snapshot", time.Hour)
	p.Do(ctx)
	if _, ok := jobs.Paused(jobs.PauseDir(data), "standby-snapshot", time.Now()); !ok {
		t.Fatal("paused")
	}
	p.Undo(ctx)
	if _, ok := jobs.Paused(jobs.PauseDir(data), "standby-snapshot", time.Now()); ok {
		t.Error("undone")
	}
	p.Do(ctx)
	s.ResumeJob(data, "standby-snapshot").Do(ctx)
	if _, ok := jobs.Paused(jobs.PauseDir(data), "standby-snapshot", time.Now()); ok {
		t.Error("resumed")
	}
	if until, _ := jobs.Paused(jobs.PauseDir(data), "x", time.Now()); !until.IsZero() {
		t.Error("x")
	}
}

// TestDockerRootForReal runs the helper container (HERMES_DOCKER_TESTS=1, with Docker and alpine:3).
func TestDockerRootForReal(t *testing.T) {
	if os.Getenv("HERMES_DOCKER_TESTS") != "1" {
		t.Skip("set HERMES_DOCKER_TESTS=1 to run the helper container")
	}
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, "docker/x"), 0o755)
	os.WriteFile(filepath.Join(home, "docker/x/a.db"), []byte("a"), 0o644)
	archive := filepath.Join(t.TempDir(), "b", "before.tgz")
	s := &Steps{Home: home, Root: DockerRoot{}}
	if err := s.BackupData([]string{"docker/x/a.db"}, archive).Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tarNames(t, archive), ","); got != "docker/x/a.db" {
		t.Errorf("%s", got)
	}
}
