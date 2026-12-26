// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/registry"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const updateManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
`

// A sync pulls nothing while the group is not idle: the kill switch, a drill, a promotion (the standby's images are then the live ones), a plan.
func TestASyncOfTheStandbyWaitsForAnIdleGroup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := loadManifestFromString(updateManifest)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := state.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if p := syncProblems(ctx, m, "a", home, db); len(p) != 0 {
		t.Fatalf("an idle group: %v", p)
	}
	os.MkdirAll(filepath.Join(home, ".config", "hermes"), 0o700)
	os.WriteFile(defaultKillSwitch(), nil, 0o600)
	os.MkdirAll(dataDir(), 0o700)
	failover.WriteDrill(failover.DrillPath(dataDir(), "a"), failover.DrillMode{Home: failover.DrillDown, Until: time.Now().Add(time.Hour)})
	db.SaveShadow(ctx, failover.LiveStateKey("a"), []byte(`{"promoted":true}`), time.Now())
	got := strings.Join(syncProblems(ctx, m, "a", home, db), "; ")
	for _, want := range []string{"kill switch", "drill mode is on", "promoted"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not among the reasons: %s", want, got)
		}
	}
}

func TestUpdateServicesRunsOnABackupOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	mf := filepath.Join(dir, "m.yaml")
	os.WriteFile(mf, []byte(updateManifest), 0o600)
	var out, errb bytes.Buffer
	if code := run([]string{"update", "services", "--manifest", mf, "--host", "atlas", "a"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "run this on one of [heracles]") {
		t.Errorf("on the home: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"update", "services", "--manifest", mf, "--host", "heracles", "zz"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "no failover group") {
		t.Errorf("an unknown group: %d %q", code, errb.String())
	}
	if code := run([]string{"update"}, &out, &errb); code != 2 {
		t.Errorf("usage: %d", code)
	}
}

// The home updates only when nothing else holds the group: not while it is promoted, nor while a receive runs here, nor under the kill switch.
func TestTheHomeUpdatesOnlyAnIdleGroup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ctx := context.Background()
	db, err := state.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if p := homeProblems(ctx, "a", "atlas", db); len(p) != 0 {
		t.Fatalf("an idle group: %v", p)
	}
	db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
	db.CreatePlan(ctx, state.Plan{ID: "r1", Group: "a", Kind: "receive", Steps: []string{"x"}, Created: time.Now()})
	os.MkdirAll(filepath.Join(home, ".config", "hermes"), 0o700)
	os.WriteFile(defaultKillSwitch(), nil, 0o600)
	got := strings.Join(homeProblems(ctx, "a", "atlas", db), "; ")
	for _, want := range []string{"kill switch", "promoted (heracles serves it)", "plan r1 (receive) is running"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not among the reasons: %s", want, got)
		}
	}
}

func TestUpdateServicesHomeRunsOnTheHomeOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	mf := filepath.Join(dir, "m.yaml")
	os.WriteFile(mf, []byte(updateManifest), 0o600)
	var out, errb bytes.Buffer
	if code := run([]string{"update", "services", "--home", "--manifest", mf, "--host", "heracles", "a"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "run this on atlas") {
		t.Errorf("on the backup: %d %q", code, errb.String())
	}
	for _, args := range [][]string{{"--apply", "a"}, {"--service", "gitea", "a"}, {"--home", "--sync-standby", "a"}} {
		if code := run(append([]string{"update", "services", "--manifest", mf}, args...), &out, &errb); code != 2 {
			t.Errorf("%v: %d", args, code)
		}
	}
}

// The backup follows only its group's home, and only for a group it is the first backup of.
func TestTheDaemonSyncsOnlyForTheGroupsHome(t *testing.T) {
	m, err := loadManifestFromString(updateManifest)
	if err != nil {
		t.Fatal(err)
	}
	d := daemonSyncer{m: m, self: "heracles", home: t.TempDir()}
	for _, c := range [][2]string{{"a", "heracles"}, {"zz", "atlas"}} {
		if _, err := d.SyncStandby(context.Background(), c[1], api.SyncRequest{Group: c[0]}); !errors.Is(err, api.ErrNotAllowed) {
			t.Errorf("group %s from %s: %v", c[0], c[1], err)
		}
	}
	if _, err := (daemonSyncer{m: m, self: "atlas"}).SyncStandby(context.Background(), "atlas", api.SyncRequest{Group: "a"}); !errors.Is(err, api.ErrNotAllowed) {
		t.Errorf("the home is not its own backup: %v", err)
	}
	if !backupOfAny(m, "heracles") || backupOfAny(m, "atlas") {
		t.Error("only a first backup answers a sync")
	}
}

// A saved update whose plan never started (refused by the kill switch, say) is dropped, not resumed past the checks.
func TestAnUpdateThatNeverStartedIsNotResumed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, _ := loadManifestFromString(updateManifest)
	db, _ := state.Open(filepath.Join(home, "state.db"))
	defer db.Close()
	os.MkdirAll(dataDir(), 0o700)
	b, _ := json.Marshal(pendingUpdate{ID: "update-a-gitea-x", Item: update.HomeItem{Service: "gitea"}})
	os.WriteFile(pendingPath("a"), b, 0o600)
	var out, errb bytes.Buffer
	if code := resumeUpdate(context.Background(), m, "a", "atlas", update.Updater{}, &executor.Runner{DB: db}, func(string) {}, &out, &errb); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	if _, err := os.Stat(pendingPath("a")); err == nil || strings.Contains(out.String(), "carrying on") {
		t.Error("the file is dropped and nothing is carried on")
	}
}

// An interrupted update of a group another host serves meanwhile is ended, not carried on: nothing is started here, the version from before is
// named again, and the group has no plan left that would hold up its failback.
func TestAnInterruptedUpdateOfAPromotedGroupIsEnded(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*state.DB, update.Updater, *localCompose, map[string]string, pendingUpdate) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		db, err := state.Open(filepath.Join(home, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		c, tags := &localCompose{healthy: true}, map[string]string{"gitea/gitea:28": "gitea/gitea@sha256:new"}
		u := update.Updater{Group: "a", HomeDir: home, Pages: filepath.Join(home, "pages"), HealthTries: 1,
			Steps: &executor.Steps{Home: home, Compose: c, Root: updateRoot{&c.log}, Health: func(context.Context, string) (string, error) { return "healthy", nil }},
			Pull:  func(context.Context, string) error { return nil },
			Tag:   func(_ context.Context, image, ref string) error { tags[ref] = image; return nil }}
		file := filepath.Join(home, "compose.yaml")
		p := pendingOf("update-a-gitea-20261225T030000", []update.HomeItem{
			{Service: "gitea", Compose: "gitea", Dir: "docker/gitea", Ref: "gitea/gitea:28", Container: "gitea", OldID: "sha256:old", From: "gitea/gitea@sha256:new", Health: "docker"},
			{Service: "gitea", Compose: "cache", Dir: "docker/gitea", Ref: "valkey/valkey:9.0", Container: "cache", OldID: "sha256:c", From: "valkey/valkey@sha256:c2", Health: "docker",
				File: file, Written: "valkey/valkey:9.0", To: "valkey/valkey:9.1"}})
		names := u.PlanForAll(p.ID, p.all()).Names()
		at := slices.IndexFunc(names, func(n string) bool { return strings.HasPrefix(n, "start ") })
		if err := db.CreatePlan(ctx, state.Plan{ID: p.ID, Group: "a", Kind: "update", Steps: names, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdatePlan(ctx, p.ID, at, state.PlanRunning, "", time.Now()); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(p)
		for f, text := range map[string]string{pendingPath("a"): string(b), filepath.Join(home, "pages", "gitea"): "Updating", file: "new", u.ComposeBackup(p.ID, file): "old"} {
			os.MkdirAll(filepath.Dir(f), 0o700)
			if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return db, u, c, tags, p
	}
	m, _ := loadManifestFromString(updateManifest)
	resume := func(db *state.DB, u update.Updater) (int, string) {
		var out, errb bytes.Buffer
		code := resumeUpdate(ctx, m, "a", "atlas", u, &executor.Runner{DB: db}, func(string) {}, &out, &errb)
		return code, out.String() + errb.String()
	}

	db, u, c, tags, p := setup(t)
	db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
	if code, text := resume(db, u); code != 0 || !strings.Contains(text, "heracles serves") {
		t.Errorf("exit %d: %s", code, text)
	}
	if len(c.log) != 0 {
		t.Errorf("no container and no data is touched: %v", c.log)
	}
	if tags["gitea/gitea:28"] != "sha256:old" {
		t.Errorf("the tag names the image from before: %v", tags)
	}
	if b, _ := os.ReadFile(p.Items[1].File); string(b) != "old" {
		t.Errorf("the compose file from before is back: %s", b)
	}
	for _, f := range []string{pendingPath("a"), filepath.Join(u.Pages, "gitea")} {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s is still there", f)
		}
	}
	if rec, _ := db.GetPlan(ctx, p.ID); rec.Status != state.PlanUndone {
		t.Errorf("the plan has ended: %+v", rec)
	}
	if run, _ := db.RunningPlan(ctx, "a"); run != nil {
		t.Errorf("a failback finds no plan running: %+v", run)
	}

	// one that cannot be put back stays as it is, to be tried again
	db, u, c, _, p = setup(t)
	db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
	u.Tag = func(context.Context, string, string) error { return errors.New("no docker") }
	if code, _ := resume(db, u); code != 1 || len(c.log) != 0 {
		t.Errorf("exit %d after %v", code, c.log)
	}
	if rec, _ := db.GetPlan(ctx, p.ID); rec.Status != state.PlanRunning {
		t.Errorf("the plan is kept: %+v", rec)
	}
	if _, err := os.Stat(pendingPath("a")); err != nil {
		t.Errorf("the update is kept: %v", err)
	}

	// under the kill switch nothing changes
	db, u, _, tags, p = setup(t)
	db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: time.Now()})
	var out, errb bytes.Buffer
	resumeUpdate(ctx, m, "a", "atlas", u, &executor.Runner{DB: db, KillSwitch: func() bool { return true }}, func(string) {}, &out, &errb)
	if rec, _ := db.GetPlan(ctx, p.ID); rec.Status != state.PlanRunning || tags["gitea/gitea:28"] != "gitea/gitea@sha256:new" {
		t.Errorf("under the kill switch: %+v %v", rec, tags)
	}

	// the home serves its group: the update is carried on
	db, u, c, _, p = setup(t)
	db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "atlas", Epoch: 3, Since: time.Now()})
	resume(db, u)
	if rec, _ := db.GetPlan(ctx, p.ID); rec.Status != state.PlanDone || strings.Join(c.log, ";") != "stop gitea gitea,cache;up gitea gitea,cache" {
		t.Errorf("carried on from its start: %+v after %v", rec, c.log)
	}
}

// The window an update run keeps open is sized to each service in turn, extended before the next, never touches the owner's own window, and is
// ended with the run (hermes #276).
func TestTheUpdateWindowIsSizedToEachService(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance")
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	w := &updateWindow{path: path, reason: "updating x", now: func() time.Time { return now }}
	w.cover(35 * time.Minute)
	st, _ := maintenance.Read(path, now)
	if !st.Active || st.Until != now.Add(35*time.Minute) {
		t.Fatalf("opened for the first service: %+v", st)
	}
	now = now.Add(30 * time.Minute)
	w.cover(50 * time.Minute)
	if st, _ = maintenance.Read(path, now); st.Until != now.Add(50*time.Minute) {
		t.Errorf("extended for the next: %+v", st)
	}
	w.close()
	if st, _ = maintenance.Read(path, now); st.Active {
		t.Errorf("ended with the run: %+v", st)
	}

	// the owner's own window is theirs
	if _, err := maintenance.Open(path, now, 10*time.Minute, "owner at work"); err != nil {
		t.Fatal(err)
	}
	w = &updateWindow{path: path, reason: "updating x", now: func() time.Time { return now }}
	w.cover(35 * time.Minute)
	w.close()
	if st, _ = maintenance.Read(path, now); !st.Active || st.Reason != "owner at work" || st.Until != now.Add(10*time.Minute) {
		t.Errorf("the owner's window is left as it is: %+v", st)
	}
}

// The plan prints each service's version as the tag list tells it, the version it would take, its range, and the newer versions it does not take
// with why (hermes #277).
func TestThePlanPrintsVersionsAndWhatWasLeftOut(t *testing.T) {
	p := update.HomePlan{Home: "prometheus", Items: []update.HomeItem{
		{Service: "mattermost", Compose: "mattermost", Ref: "mattermost/mattermost-team-edition:12.1.0@sha256:aaa", Range: "patch", Current: "12.1.0",
			Candidate: "12.1.2", InRange: true, Action: update.HomeUpdate, Detail: "update: patch takes 12.1.2",
			ReleaseNotes: "https://hub.docker.com/r/mattermost/mattermost-team-edition/tags?name=12.1.2",
			Newer:        []update.Newer{{Version: "13.0.1", Level: "major", Why: "a major: outside update: patch", Notes: "https://docs.example/13.0.1"}}},
		{Service: "librechat", Compose: "mongodb", Ref: "mongo:latest", Current: "8.0.20", Candidate: "9.0.1", Action: update.HomeOutside, Detail: "latest points at 9.0.1"},
		{Service: "pds", Compose: "pds", Ref: "ghcr.io/bluesky-social/pds:0.4.5051", Action: update.HomeCurrent, Note: "the registry's tags: no"},
	}}
	var b bytes.Buffer
	printHomePlan(&b, p)
	s := b.String()
	for _, want := range []string{"SERVICE", "VERSION", "UPDATE", "mattermost/mattermost-team-edition:12.1.0 ", "12.1.0 -> 12.1.2", "patch", "8.0.20 -> 9.0.1",
		"newer versions not taken:", "13.0.1", "a major: outside update: patch", "https://docs.example/13.0.1",
		"release notes of the versions to take:", "tags?name=12.1.2", "versions not read:", "pds: the registry's tags: no",
		"3 services: 1 to update, 1 current, 1 outside their range."} {
		if !strings.Contains(s, want) {
			t.Errorf("want %q in:\n%s", want, s)
		}
	}
	if strings.Contains(s, "sha256:aaa") {
		t.Errorf("the digest pin is left to the JSON:\n%s", s)
	}
}

// The plan names what each update archives, so that the downtime can be judged before --apply, and marks a list the manifest limits (hermes #349).
func TestThePlanNamesWhatEachUpdateArchives(t *testing.T) {
	p := update.HomePlan{Group: "c", Home: "prometheus", Items: []update.HomeItem{
		{Service: "gitea", Compose: "gitea", Dir: "/h/docker/gitea", Ref: "gitea/gitea:28.3.0", Action: update.HomeUpdate, Scoped: true,
			Paths: []string{"docker/gitea/data/gitea/gitea.db", "docker/gitea/data/gitea/conf"}},
		{Service: "immich", Compose: "immich-server", Dir: "/h/docker/immich", Ref: "ghcr.io/immich-app/immich-server:v3", Action: update.HomeUpdate,
			Paths: []string{"docker/immich/postgres"}},
		{Service: "immich", Compose: "immich-machine-learning", Dir: "/h/docker/immich", Ref: "ghcr.io/immich-app/immich-machine-learning:v3",
			Action: update.HomeUpdate, Paths: []string{"docker/immich/postgres"}},
		{Service: "caddy", Compose: "caddy", Dir: "/h/docker/caddy", Ref: "caddy:2", Action: update.HomeUpdate},
		{Service: "pds", Compose: "pds", Ref: "ghcr.io/bluesky-social/pds:0.4", Action: update.HomeCurrent, Paths: []string{"docker/pds"}},
	}}
	var b bytes.Buffer
	printHomePlan(&b, p)
	s := b.String()
	_, after, ok := strings.Cut(s, "and all a rollback restores:\n")
	if !ok {
		t.Fatalf("no archive section:\n%s", s)
	}
	lines := strings.Split(strings.TrimSpace(strings.Split(after, "\n\n")[0]), "\n")
	want := []string{"gitea docker/gitea/data/gitea/gitea.db, docker/gitea/data/gitea/conf (update.archive)", "immich docker/immich/postgres", "caddy nothing"}
	if len(lines) != len(want) {
		t.Fatalf("one line per update plan, none for pds: %q", lines)
	}
	for i, l := range lines {
		if got := strings.Join(strings.Fields(l), " "); got != want[i] {
			t.Errorf("line %d: %q, want %q", i, got, want[i])
		}
	}
}

// A Docker that cannot ask the registry (Iolaus's) falls back to the registry's API; a failure there keeps the service UNKNOWN, never BUILT.
func TestRemoteOrAsksTheRegistryWhenDockerCannot(t *testing.T) {
	cannot := func(context.Context, string) (string, error) {
		return "", update.ErrCannotAsk
	}
	var asked string
	ok := func(_ context.Context, ref, tag string) (string, error) {
		asked = ref + " " + tag
		return "sha256:m2", nil
	}
	got, err := remoteOr(cannot, ok)(context.Background(), "eclipse-mosquitto:2.0.22")
	if err != nil || got != "eclipse-mosquitto@sha256:m2" || asked != "eclipse-mosquitto:2.0.22 2.0.22" {
		t.Fatalf("got %q %v (asked %q)", got, err, asked)
	}
	if _, err := remoteOr(cannot, ok)(context.Background(), "portainer/agent"); err != nil || asked != "portainer/agent latest" {
		t.Errorf("no tag: %v (asked %q)", err, asked)
	}
	missing := func(context.Context, string, string) (string, error) { return "", registry.ErrNotFound }
	if _, err := remoteOr(cannot, missing)(context.Background(), "rootiest-hub:latest"); !errors.Is(err, registry.ErrNotFound) || errors.Is(err, update.ErrCannotAsk) {
		t.Errorf("not found: %v", err)
	}
	down := func(context.Context, string, string) (string, error) { return "", errors.New("connection refused") }
	if _, err := remoteOr(cannot, down)(context.Background(), "eclipse-mosquitto:2.0.22"); !errors.Is(err, update.ErrCannotAsk) {
		t.Errorf("down: %v", err)
	}
	// a Docker that can ask is not second-guessed
	called := false
	if got, _ := remoteOr(func(context.Context, string) (string, error) { return "x@sha256:a", nil },
		func(context.Context, string, string) (string, error) { called = true; return "", nil })(context.Background(), "x:1"); got != "x@sha256:a" || called {
		t.Errorf("docker asked: %q, registry called %v", got, called)
	}
}

// The home's check before a tag move: the backup says whether its own compose file could follow, and changes nothing.
func TestTheDaemonChecksAMoveWithoutMakingIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := loadManifestFromString(updateManifest)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "docker", "gitea")
	os.MkdirAll(dir, 0o755)
	compose := "services:\n  gitea:\n    image: gitea/gitea:28.3.0@sha256:aa\n"
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(compose), 0o644)
	os.MkdirAll(dataDir(), 0o700)
	d := daemonSyncer{m: m, self: "heracles", home: home}
	mv := &api.SyncMove{Service: "gitea", Compose: "gitea", From: "gitea/gitea:28.3.0@sha256:aa", To: "gitea/gitea:28.3.2@sha256:bb"}
	if _, err := d.SyncStandby(context.Background(), "atlas", api.SyncRequest{Group: "a", Move: mv, Check: true}); err != nil {
		t.Fatalf("a backup that can follow: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "compose.yaml")); string(b) != compose {
		t.Errorf("a check changed the file:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(home, ".hermes-update")); err == nil {
		t.Error("a check kept a copy")
	}
	other := *mv
	other.From = "gitea/gitea:28.2.0@sha256:99"
	if _, err := d.SyncStandby(context.Background(), "atlas", api.SyncRequest{Group: "a", Move: &other, Check: true}); err == nil || !strings.Contains(err.Error(), "move it by hand") {
		t.Errorf("a backup whose file names another image: %v", err)
	}
	stranger := *mv
	stranger.Service = "memos"
	if _, err := d.SyncStandby(context.Background(), "atlas", api.SyncRequest{Group: "a", Move: &stranger, Check: true}); err == nil || !strings.Contains(err.Error(), "not a service of group a") {
		t.Errorf("a service of no group: %v", err)
	}
	os.MkdirAll(filepath.Join(home, ".config", "hermes"), 0o700)
	os.WriteFile(defaultKillSwitch(), nil, 0o600)
	if _, err := d.SyncStandby(context.Background(), "atlas", api.SyncRequest{Group: "a", Move: mv, Check: true}); err == nil || !strings.Contains(err.Error(), "kill switch") {
		t.Errorf("the kill switch: %v", err)
	}
}
