// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build docker

// The install as it runs on a home: the static Hermes binary, as root in the helper container, over root-owned and other users' files.
// Needs Docker and the helper image: go test -tags docker ./internal/failback/

package failback

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
)

func TestInstallInTheHelperContainer(t *testing.T) {
	ctx := context.Background()
	bin := filepath.Join(t.TempDir(), "hermes")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/hermes")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	home := t.TempDir()
	root := executor.DockerRoot{}
	sh := func(script string) string {
		t.Helper()
		out, err := exec.Command("docker", "run", "--rm", "--network", "none", "-v", home+":/h", executor.HelperImage, "sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { sh("rm -rf /h/docker /h/.hermes-failback") })
	uid := os.Getuid()
	// the home's own: a root-only file, another user's queue, Hermes's user's database
	sh(`set -e; mkdir -p /h/docker/gitea/data/gitea/conf /h/docker/gitea/data/gitea/queues
		echo "the home's" > /h/docker/gitea/data/gitea/conf/app.ini; chmod 600 /h/docker/gitea/data/gitea/conf/app.ini; chown 0:0 /h/docker/gitea/data/gitea/conf /h/docker/gitea/data/gitea/conf/app.ini
		echo "the home's queue" > /h/docker/gitea/data/gitea/queues/q; chown -R 10001:10001 /h/docker/gitea/data/gitea/queues
		echo "the home's database" > /h/docker/gitea/data/gitea/gitea.db; chmod 640 /h/docker/gitea/data/gitea/gitea.db
		chown ` + strconv.Itoa(uid) + ":" + strconv.Itoa(uid) + ` /h/docker /h/docker/gitea /h/docker/gitea/data /h/docker/gitea/data/gitea /h/docker/gitea/data/gitea/gitea.db`)
	// staged, by Hermes's user
	file(t, home, ".hermes-failback/a/stage/gitea/d1/gitea/conf/app.ini", "the backup's")
	file(t, home, ".hermes-failback/a/stage/gitea/d1/gitea/conf/new.ini", "new")
	file(t, home, ".hermes-failback/a/stage/gitea/d0.db", "the backup's database")
	m := load(t, fleet)
	delete(m.Services, "portainer") // gitea only

	if err := InstallStep(root, bin, m, "a", home).Do(ctx); err != nil {
		t.Fatal(err)
	}
	got := sh(`cd /h/docker/gitea/data/gitea && for f in conf conf/app.ini conf/new.ini queues/q gitea.db; do echo "$f $(stat -c '%u %a' $f) $(cat $f 2>/dev/null)"; done`)
	want := strings.Join([]string{
		"conf 0 755 ",
		"conf/app.ini 0 644 the backup's", // the home's owner; the backup's mode
		"conf/new.ini 0 644 new",          // its directory's owner
		"queues/q 10001 644 the home's queue",
		"gitea.db " + strconv.Itoa(uid) + " 640 the backup's database",
	}, "\n")
	if got != want {
		t.Errorf("installed:\n%s\nwant:\n%s", got, want)
	}
	if err := InstallStep(root, bin, m, "a", home).Undo(ctx); err != nil {
		t.Fatal(err)
	}
	got = sh(`cd /h/docker/gitea/data/gitea && for f in conf/app.ini queues/q gitea.db; do echo "$f $(stat -c '%u %a' $f) $(cat $f)"; done; ls conf`)
	want = "conf/app.ini 0 600 the home's\nqueues/q 10001 644 the home's queue\ngitea.db " + strconv.Itoa(uid) + " 640 the home's database\napp.ini"
	if got != want {
		t.Errorf("restored:\n%s\nwant:\n%s", got, want)
	}
	if err := ClearStep(root, bin, m, "a", home).Do(ctx); err != nil {
		t.Fatal(err)
	}
	if got := sh(`ls /h/.hermes-failback/a`); got != "install.json\nold\nrejected\nstage" && got != "install.json\nstage" {
		t.Logf("after clear: %s", got)
	}
	if got := sh(`find /h/.hermes-failback/a/old /h/.hermes-failback/a/rejected -type f 2>/dev/null | wc -l`); got != "0" {
		t.Errorf("cleared: %s file(s) left", got)
	}
}
