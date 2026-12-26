// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package executor

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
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
	if st, err := os.Stat(archive); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the archive is readable by its owner alone: %v %v", st.Mode(), err)
	}
	if s := lr.scripts[0]; !strings.Contains(s, fmt.Sprintf("chown %d:%d /b/'before.tgz'.tmp", os.Getuid(), os.Getgid())) {
		t.Errorf("the archive is handed to the user Hermes runs as: %s", s)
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

// The undo of an update: what the new version wrote is moved aside and the archive taken before it is back, a second time too.
func TestRestoreDataPutsTheArchiveBack(t *testing.T) {
	home := t.TempDir()
	write := func(f, body string) {
		os.MkdirAll(filepath.Join(home, filepath.Dir(f)), 0o755)
		os.WriteFile(filepath.Join(home, f), []byte(body), 0o644)
	}
	write("docker/pocket-id/data/pocket-id.db", "schema 1")
	write("docker/pocket-id/data/uploads/a.png", "a")
	lr := &localRoot{}
	s := &Steps{Home: home, Root: lr}
	archive := filepath.Join(t.TempDir(), "update-a", "before.tgz")
	paths := []string{"docker/pocket-id/data"}
	if err := s.BackupData(paths, archive).Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	// the new version migrates the database and adds a file
	write("docker/pocket-id/data/pocket-id.db", "schema 2")
	write("docker/pocket-id/data/pocket-id.db-wal", "wal of schema 2")
	write("docker/pocket-id/data/new.txt", "new")
	restore := s.RestoreData(paths, archive, "20261023T0500")
	for i := 0; i < 2; i++ {
		if err := restore.Do(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	read := func(f string) string { b, _ := os.ReadFile(filepath.Join(home, f)); return string(b) }
	if read("docker/pocket-id/data/pocket-id.db") != "schema 1" || read("docker/pocket-id/data/uploads/a.png") != "a" {
		t.Error("the archived data is back")
	}
	for _, f := range []string{"docker/pocket-id/data/new.txt", "docker/pocket-id/data/pocket-id.db-wal"} {
		if _, err := os.Stat(filepath.Join(home, f)); err == nil {
			t.Errorf("%s is from the new version: it is not left in the restored data", f)
		}
	}
	// the second run replaces what the first restored; what the new version wrote is still aside
	if read("docker/pocket-id/data.hermes-undone-20261023T0500/pocket-id.db") != "schema 2" || read("docker/pocket-id/data.hermes-undone-20261023T0500/new.txt") != "new" {
		t.Error("the new version's data is kept aside, not deleted")
	}
	if m := lr.mounts[len(lr.mounts)-1]; m[0].ReadOnly || !m[1].ReadOnly {
		t.Errorf("the home is written, the archive only read: %+v", m)
	}
	if err := s.RestoreData(paths, filepath.Join(t.TempDir(), "none.tgz"), "x").Do(context.Background()); err == nil {
		t.Error("no archive: nothing is moved aside")
	}
	if _, err := os.Stat(filepath.Join(home, "docker/pocket-id/data")); err != nil {
		t.Error("a missing archive leaves the data where it is")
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

// A helper container goes on when the command that started it dies. One whose step is cut short is killed, so that a plan carried on does not run the step
// again beside it.
func TestAHelperContainerEndsWithItsStep(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	fake := "#!/bin/sh\necho \"$1 $3 $4\" >> " + shQuote(log) + "\n" +
		"if [ \"$1\" = kill ]; then echo \"$2\" > " + shQuote(filepath.Join(dir, "killed")) + "; exit 0; fi\n" +
		"while [ ! -e " + shQuote(filepath.Join(dir, "killed")) + " ]; do sleep 0.02; done\nexit 137\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- DockerRoot{}.Run(ctx, []Mount{{Host: dir, Container: "/h"}}, "tar") }()
	var name string
	for i := 0; i < 500 && name == ""; i++ {
		time.Sleep(10 * time.Millisecond)
		b, _ := os.ReadFile(log)
		if f := strings.Fields(string(b)); len(f) == 3 {
			name = f[2]
		}
	}
	if !strings.HasPrefix(name, HelperPrefix) {
		t.Fatalf("started as %q", name)
	}
	stop()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("a step that was cut short is not done")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it does not end")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "killed")); strings.TrimSpace(string(b)) != name {
		t.Errorf("killed %q, not %q", b, name)
	}
}
