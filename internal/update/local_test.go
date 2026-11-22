// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const scopeManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas]}
  d: {home: atlas, backups: [heracles], drill: true}
services:
  pocket-id: {compose: docker/pocket-id, home: atlas, fallbacks: [heracles], failover: a}
  hub: {compose: docker/hub, live: [atlas, heracles], failover: b, standby_containers: {atlas: [hub-support]}}
  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}
  joplin: {compose: docker/joplin, home: atlas, failover: none}
  ntfy: {compose: docker/ntfy, live: [atlas, heracles], data: [{path: docker/ntfy/lib/user.db, kind: sqlite}]}
  caddy: {compose: docker/caddy, live: [atlas, heracles]}
  mattermost: {compose: docker/mattermost, home: heracles, failover: none}
  restic-server: {compose: docker/restic-server, home: heracles, fallbacks: [atlas], failover: none}
`

func scopeOf(t *testing.T, self string) Scope {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(scopeManifest))
	if err != nil {
		t.Fatal(err)
	}
	return ScopeOf(m, self)
}

// hermes update all covers the services that run here outside the groups, the groups this host is the home of, and says why the rest is not
// updated here.
func TestTheScopeOfAHost(t *testing.T) {
	sc := scopeOf(t, "atlas")
	if got := strings.Join(sc.Local, ","); got != "caddy,joplin,ntfy" {
		t.Errorf("atlas's own services: %s", got)
	}
	if got := strings.Join(sc.GroupNames(), ","); got != "a" || strings.Join(sc.Groups["a"], ",") != "pocket-id" || sc.GroupOf("pocket-id") != "a" {
		t.Errorf("atlas is group a's home: %v", sc.Groups)
	}
	for id, want := range map[string]string{
		"hub":           "group b's: updated on its home heracles",
		"drill":         "drill group d's: never updated",
		"restic-server": "a standby copy of heracles's: updated there",
	} {
		if !strings.Contains(sc.Elsewhere[id], want) {
			t.Errorf("%s: %q, want %q", id, sc.Elsewhere[id], want)
		}
	}
	if _, ok := sc.Elsewhere["mattermost"]; ok {
		t.Error("a service with no copy here is not listed")
	}
	sc = scopeOf(t, "heracles")
	if got := strings.Join(sc.Local, ","); got != "caddy,mattermost,ntfy,restic-server" || strings.Join(sc.Groups["b"], ",") != "hub" {
		t.Errorf("heracles: %v %v", sc.Local, sc.Groups)
	}
	if !strings.Contains(sc.Elsewhere["pocket-id"], "group a's: updated on its home atlas") {
		t.Errorf("a group's standby copy follows its home: %v", sc.Elsewhere)
	}
}

// Every compose service of each local service is its own item, even two that run the same image; a project that cannot be read is said.
func TestLocalUsesListEveryComposeService(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{"docker/a", "docker/b", "docker/broken"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := &manifest.Manifest{Services: map[string]manifest.Service{
		"a": {Compose: "docker/a"}, "b": {Compose: "docker/b"}, "broken": {Compose: "docker/broken"}, "gone": {Compose: "docker/gone"}}}
	compose := func(_ context.Context, dir string) (standby.Compose, error) {
		switch filepath.Base(dir) {
		case "a":
			return standby.Compose{Project: "a", Services: map[string]standby.ComposeService{"a": {Image: "gitea/runner:6"}, "db": {Image: "postgres:16"}}}, nil
		case "b":
			return standby.Compose{Project: "b", Services: map[string]standby.ComposeService{"runner": {Image: "gitea/runner:6"}, "web": {Build: &standby.ComposeBuild{}}}}, nil
		}
		return standby.Compose{}, errors.New("yaml: bad")
	}
	uses, unread, err := LocalUses(m, "atlas", home, []string{"a", "b", "broken", "gone"}, compose)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, u := range uses {
		got = append(got, u.Label+"="+u.Ref)
	}
	if want := "a=gitea/runner:6,a/db=postgres:16,b/runner=gitea/runner:6,b/web=b-web:latest"; strings.Join(got, ",") != want {
		t.Errorf("uses:\n got %s\nwant %s", strings.Join(got, ","), want)
	}
	if len(unread) != 2 || !strings.Contains(unread[0].Detail, "cannot read") || !strings.Contains(unread[1].Detail, "is not on atlas") {
		t.Errorf("unread: %+v", unread)
	}
}

// A pair on shared data is not updated one copy at a time, and a runner waits for the host's CI jobs to end (hermes #276).
func TestPairsAndBusyRunnersAreNotUpdated(t *testing.T) {
	uses := []standby.Use{
		{Service: "ntfy", Compose: "ntfy", Ref: "binwiederhier/ntfy:v2"},
		{Service: "livesync", Compose: "livesync", Ref: "couchdb:3.5"},
		{Service: "caddy", Compose: "caddy", Ref: "caddy:2"},
		{Service: "runner", Compose: "runner", Ref: "docker.io/gitea/runner:6"},
	}
	jobs := []string{"GITEA-ACTIONS-TASK-1_build"}
	var jobsErr error
	h := &HomePlanner{Self: "atlas",
		Uses: func(context.Context) ([]standby.Use, []standby.Result, error) { return uses, nil, nil },
		Running: func(_ context.Context, _, c string) (Running, error) {
			return Running{Container: c, ImageID: "sha256:old", Digests: []string{"x@sha256:old"}, Healthy: true, State: "running"}, nil
		},
		Remote:     func(_ context.Context, ref string) (string, error) { return imageRepoAt(ref, "new"), nil },
		Locked:     func(string) string { return "" },
		HealthHTTP: func(string) string { return "" },
		Paths:      func(string) []string { return nil },
		Jobs:       func(context.Context) ([]string, error) { return jobs, jobsErr },
		Live: func(s string) []string {
			if s == "runner" {
				return nil
			}
			return []string{"heracles"}
		},
		Shares: func(s string) bool { return s == "ntfy" },
	}
	plan := func() map[string]HomeItem {
		p, err := h.Plan(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]HomeItem{}
		for _, it := range p.Items {
			got[it.Service] = it
		}
		return got
	}
	got := plan()
	if it := got["ntfy"]; it.Action != HomePaired || !strings.Contains(it.Detail, "runs on heracles at the same time") {
		t.Errorf("ntfy shares its data with heracles's copy: %+v", it)
	}
	if it := got["livesync"]; it.Action != HomePaired {
		t.Errorf("a database that runs on two hosts is a pair, even with no data in the manifest: %+v", it)
	}
	if it := got["caddy"]; it.Action != HomeUpdate {
		t.Errorf("a live service with nothing shared is updated on each host on its own: %+v", it)
	}
	if it := got["runner"]; it.Action != HomeBusy || !strings.Contains(it.Detail, "GITEA-ACTIONS-TASK-1_build") || !it.Runner {
		t.Errorf("a runner waits while a job runs: %+v", it)
	}
	jobs = nil
	if it := plan()["runner"]; it.Action != HomeUpdate || !it.Runner {
		t.Errorf("an idle runner is updated: %+v", it)
	}
	jobsErr = errors.New("docker: no socket")
	if it := plan()["runner"]; it.Action != HomeUnknown {
		t.Errorf("jobs that cannot be listed are not taken to be none: %+v", it)
	}
	if _, err := h.Plan(context.Background(), []string{"nope"}); err == nil || !strings.Contains(err.Error(), "atlas has no service \"nope\"") {
		t.Errorf("a service named that is not here: %v", err)
	}
}

func TestIsRunner(t *testing.T) {
	for ref, want := range map[string]bool{"docker.io/gitea/runner:6.0.0@sha256:f9": true, "gitea/act_runner:0.2": true, "gitea/gitea:28": false, "ghcr.io/x/runner-images:1": false} {
		if IsRunner(ref) != want {
			t.Errorf("IsRunner(%q) = %v", ref, !want)
		}
	}
}

// A runner's update looks again right before it stops the runner: a job that started since the plan undoes the update before anything stopped.
func TestARunnersUpdateStopsShortOfAJobThatStarted(t *testing.T) {
	f := &fakeDocker{tags: map[string]string{"gitea/gitea:28": "sha256:old"}, healthy: true, running: "sha256:old"}
	u, r := updaterFor(t, f, "")
	u.Group = ""
	u.Jobs = func(context.Context) ([]string, error) { return []string{"GITEA-ACTIONS-TASK-9"}, nil }
	it := giteaItem
	it.Runner = true
	plan := u.PlanFor("update-gitea-1", it)
	if names := strings.Join(plan.Names(), " | "); !strings.Contains(names, "check that no CI job runs here | stop docker/gitea") {
		t.Errorf("the check is the step before the stop: %s", names)
	}
	if plan.Group != "service:gitea" {
		t.Errorf("a service outside the groups has its own plan key: %s", plan.Group)
	}
	res, err := r.Run(context.Background(), plan)
	if err != nil || res.Status != state.PlanUndone || !strings.Contains(res.Err.Error(), "GITEA-ACTIONS-TASK-9") {
		t.Fatalf("a job that started is a reason to stop: %v %+v", err, res)
	}
	if strings.Contains(strings.Join(f.log, ","), "stop") {
		t.Errorf("the runner was never stopped: %v", f.log)
	}
	if got := u.Archive("update-gitea-1"); !strings.HasSuffix(got, ".hermes-update/services/update-gitea-1.tgz") {
		t.Errorf("the archives of services outside the groups: %s", got)
	}
}
