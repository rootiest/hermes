// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const mmCompose = `# Mattermost on Prometheus
services:
  postgres:
    image: postgres:16.16-alpine@sha256:0adb   # the database
    restart: unless-stopped
  mattermost:
    depends_on: [postgres]
    image: "mattermost/mattermost-team-edition:12.1.0@sha256:3592"
    environment:
      MM_SQLSETTINGS_DRIVERNAME: postgres
`

func TestSetImageChangesOnlyTheImage(t *testing.T) {
	out, err := SetImage([]byte(mmCompose), "postgres", "postgres:16.16-alpine@sha256:0adb", "postgres:16.17-alpine@sha256:beef")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(mmCompose, "postgres:16.16-alpine@sha256:0adb", "postgres:16.17-alpine@sha256:beef", 1)
	if string(out) != want {
		t.Errorf("plain:\n%s", out)
	}
	out, err = SetImage([]byte(mmCompose), "mattermost", "mattermost/mattermost-team-edition:12.1.0@sha256:3592", "mattermost/mattermost-team-edition:12.1.2@sha256:aa")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `    image: "mattermost/mattermost-team-edition:12.1.2@sha256:aa"`+"\n") || !strings.Contains(string(out), "# the database") {
		t.Errorf("quoted, the rest kept:\n%s", out)
	}
	// run twice: nothing more to change
	again, err := SetImage(out, "mattermost", "mattermost/mattermost-team-edition:12.1.0@sha256:3592", "mattermost/mattermost-team-edition:12.1.2@sha256:aa")
	if err != nil || string(again) != string(out) {
		t.Errorf("a second run changes nothing: %v", err)
	}
	if _, err := SetImage([]byte(mmCompose), "mattermost", "mattermost/mattermost-team-edition:12.0.0", "x:1"); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Errorf("a file changed since the plan is refused: %v", err)
	}
	if _, err := SetImage([]byte(mmCompose), "nope", "a", "b"); err == nil {
		t.Error("a service with no image is refused")
	}
}

func TestImageAtFindsTheFileThatNamesTheImage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(mmCompose), 0o644); err != nil {
		t.Fatal(err)
	}
	f, img, err := ImageAt(dir, "postgres", nil)
	if err != nil || f != filepath.Join(dir, "compose.yaml") || img != "postgres:16.16-alpine@sha256:0adb" {
		t.Errorf("default file: %q %q %v", f, img, err)
	}
	// a later file of the project overrides the image
	over := filepath.Join(dir, "override.yaml")
	if err := os.WriteFile(over, []byte("services:\n  postgres:\n    image: postgres:17\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, img, err = ImageAt(dir, "postgres", []string{filepath.Join(dir, "compose.yaml"), over})
	if err != nil || f != over || img != "postgres:17" {
		t.Errorf("override: %q %q %v", f, img, err)
	}
	if err := os.WriteFile(over, []byte("services:\n  postgres:\n    image: postgres:${PG}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ImageAt(dir, "postgres", []string{"compose.yaml", "override.yaml"}); err == nil || !strings.Contains(err.Error(), "variable") {
		t.Errorf("a variable is not moved: %v", err)
	}
	if got := MovedImage("docker.io/gitea/runner:6.0.0@sha256:f9", "6.0.1", "sha256:aa"); got != "docker.io/gitea/runner:6.0.1@sha256:aa" {
		t.Errorf("moved: %s", got)
	}
	if got := MovedImage("couchdb:3.5.3", "3.5.4", "sha256:aa"); got != "couchdb:3.5.4" {
		t.Errorf("moved without a pin: %s", got)
	}
}

// composeDocker runs what the compose file names: up reads the file, as compose does.
type composeDocker struct {
	file, healthyOn, running string
	log                      []string
}

func (c *composeDocker) Up(_ context.Context, _ string, _ ...string) error {
	b, err := os.ReadFile(c.file)
	if err != nil {
		return err
	}
	n, err := imageNode(b, "mattermost")
	if err != nil {
		return err
	}
	c.running = n.Value
	c.log = append(c.log, "up "+n.Value)
	return nil
}

func (c *composeDocker) Stop(context.Context, string, ...string) error {
	c.log = append(c.log, "stop")
	return nil
}

func moveUpdater(t *testing.T, c *composeDocker) (Updater, *executor.Runner, HomeItem) {
	t.Helper()
	home := t.TempDir()
	c.file = filepath.Join(home, "docker/mattermost/compose.yaml")
	if err := os.MkdirAll(filepath.Dir(c.file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.file, []byte(mmCompose), 0o640); err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	steps := &executor.Steps{Home: home, Compose: c,
		Health: func(context.Context, string) (string, error) {
			if c.running == c.healthyOn {
				return "healthy", nil
			}
			return "unhealthy", nil
		},
		Sleep: func(context.Context, time.Duration) error { return nil }}
	u := Updater{HomeDir: home, Steps: steps, HealthTries: 2,
		Pull: func(_ context.Context, from string) error { c.log = append(c.log, "pull "+from); return nil },
		Tag:  func(_ context.Context, image, ref string) error { c.log = append(c.log, "tag "+ref); return nil }}
	it := HomeItem{Service: "mattermost", Compose: "mattermost", Dir: "docker/mattermost", Ref: "mattermost/mattermost-team-edition:12.1.0@sha256:3592",
		Container: "mattermost", OldID: "sha256:old", From: "mattermost/mattermost-team-edition@sha256:aa", Health: "docker",
		File: c.file, Written: "mattermost/mattermost-team-edition:12.1.0@sha256:3592", To: "mattermost/mattermost-team-edition:12.1.2@sha256:aa",
		Current: "12.1.0", Candidate: "12.1.2", Action: HomeUpdate}
	return u, &executor.Runner{DB: db}, it
}

// The move to a newer tag edits the compose file after keeping it; compose then starts the new version.
func TestAMoveEditsTheComposeFile(t *testing.T) {
	c := &composeDocker{healthyOn: "mattermost/mattermost-team-edition:12.1.2@sha256:aa"}
	u, r, it := moveUpdater(t, c)
	res, err := r.Run(context.Background(), u.PlanFor("update-mattermost-1", it))
	if err != nil || res.Status != state.PlanDone {
		t.Fatalf("%v %+v %v", err, res, c.log)
	}
	want := "pull mattermost/mattermost-team-edition@sha256:aa,stop,tag mattermost/mattermost-team-edition:12.1.2,up mattermost/mattermost-team-edition:12.1.2@sha256:aa"
	if got := strings.Join(c.log[1:], ","); got != want {
		t.Errorf("steps:\n got %s\nwant %s", got, want)
	}
	b, _ := os.ReadFile(c.file)
	if string(b) != strings.Replace(mmCompose, "12.1.0@sha256:3592", "12.1.2@sha256:aa", 1) {
		t.Errorf("the compose file:\n%s", b)
	}
	if st, _ := os.Stat(c.file); st.Mode().Perm() != 0o640 {
		t.Errorf("its mode is kept: %v", st.Mode())
	}
	if kept, err := os.ReadFile(u.ComposeBackup("update-mattermost-1", c.file)); err != nil || string(kept) != mmCompose {
		t.Errorf("the file from before is kept: %v", err)
	}
}

// A move whose new version is not healthy is rolled back with its compose file, so compose starts the old pinned image again (the limit of #258).
func TestARolledBackMovePutsTheComposeFileBack(t *testing.T) {
	c := &composeDocker{healthyOn: "never"}
	u, r, it := moveUpdater(t, c)
	res, err := r.Run(context.Background(), u.PlanFor("update-mattermost-2", it))
	if err != nil || res.Status != state.PlanUndone {
		t.Fatalf("%v %+v", err, res)
	}
	b, _ := os.ReadFile(c.file)
	if string(b) != mmCompose {
		t.Errorf("the compose file is back:\n%s", b)
	}
	if c.running != "mattermost/mattermost-team-edition:12.1.0@sha256:3592" {
		t.Errorf("the old version runs again: %s (%v)", c.running, c.log)
	}
}

// A backup follows the home's move in its own compose file: the same image moves (its repository kept as written), a file already moved is left,
// any other image is refused, and a check writes nothing.
func TestABackupFollowsTheHomesMove(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "compose.yaml")
	backupCompose := strings.Replace(mmCompose, `"mattermost/mattermost-team-edition:12.1.0@sha256:3592"`, `docker.io/mattermost/mattermost-team-edition:12.1.0@sha256:3592`, 1)
	if err := os.WriteFile(file, []byte(backupCompose), 0o640); err != nil {
		t.Fatal(err)
	}
	from, to := "mattermost/mattermost-team-edition:12.1.0@sha256:3592", "mattermost/mattermost-team-edition:12.1.2@sha256:aa"
	keep := filepath.Join(t.TempDir(), "keep", "compose.yaml")
	if f, moved, err := FollowMove(dir, "mattermost", from, to, keep, true); err != nil || moved || f != file {
		t.Fatalf("check: %q %v %v", f, moved, err)
	}
	if b, _ := os.ReadFile(file); string(b) != backupCompose {
		t.Fatal("a check changed the file")
	}
	if _, err := os.Stat(keep); err == nil {
		t.Fatal("a check kept a copy")
	}
	if _, moved, err := FollowMove(dir, "mattermost", from, to, keep, false); err != nil || !moved {
		t.Fatalf("move: %v %v", moved, err)
	}
	want := strings.Replace(backupCompose, "12.1.0@sha256:3592", "12.1.2@sha256:aa", 1)
	if b, _ := os.ReadFile(file); string(b) != want {
		t.Errorf("moved:\n%s", b)
	}
	if b, _ := os.ReadFile(keep); string(b) != backupCompose {
		t.Errorf("the copy is not the file from before")
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
	// asked again: nothing to move, the first copy stays
	if _, moved, err := FollowMove(dir, "mattermost", from, to, keep, false); err != nil || moved {
		t.Errorf("again: %v %v", moved, err)
	}
	if _, _, err := FollowMove(dir, "mattermost", from, to, keep, true); err != nil {
		t.Errorf("check after: %v", err)
	}
	// a backup whose file names another image (another digest) is refused, checked or not
	for _, check := range []bool{true, false} {
		if _, _, err := FollowMove(dir, "postgres", "postgres:16.16-alpine@sha256:ffff", "postgres:16.17-alpine@sha256:beef", keep, check); err == nil || !strings.Contains(err.Error(), "move it by hand") {
			t.Errorf("another image (check %v): %v", check, err)
		}
	}
	if _, _, err := FollowMove(dir, "nothing", from, to, keep, true); err == nil {
		t.Error("a compose service the file does not have")
	}
}
