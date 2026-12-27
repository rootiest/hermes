// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type fakeContainers struct {
	dockeract.API
	cts []dockeract.Container
}

func (f fakeContainers) Containers(context.Context) ([]dockeract.Container, error) { return f.cts, nil }

func labelled(name, state, dir, svc string) dockeract.Container {
	return dockeract.Container{Name: name, State: state, Labels: map[string]string{
		"com.docker.compose.project.working_dir": dir, "com.docker.compose.service": svc}}
}

// The home is asked to start what its fence stopped only once the fence can no longer act on the marker that is gone.
func TestTheHomeIsAskedAfterItsFenceForgetsAnUndonePromotion(t *testing.T) {
	if failover.HomeStartAfter < fence.DefaultParams.FreshFor+fence.Every {
		t.Errorf("%s is sooner than the fence's %s and a look", failover.HomeStartAfter, fence.DefaultParams.FreshFor)
	}
}

func TestTheFenceFindsTheGroupsCopiesRunningOnThisHost(t *testing.T) {
	m, err := loadManifestFromString(`version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas], receive: {containers: {hub: [hub-support]}}}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b}
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := fenceGroups(m, "atlas"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("atlas is a's home: %v", got)
	}
	docker := fakeContainers{cts: []dockeract.Container{
		labelled("gitea", "running", "/h/docker/gitea", "gitea"),
		labelled("gitea-db", "running", "/h/docker/gitea", "db"),
		labelled("gitea-old", "exited", "/h/docker/gitea", "old"), // not running: nothing to stop
		labelled("caddy", "running", "/h/docker/caddy", "caddy"),  // another project
		labelled("hub-web", "running", "/h/docker/hub", "web"),
		labelled("hub-support", "running", "/h/docker/hub", "hub-support"),
	}}
	got, err := fenceCopies(m, "a", "atlas", "/h", docker)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range got {
		names = append(names, c.String())
	}
	if strings.Join(names, " ") != "gitea/gitea gitea/db" {
		t.Errorf("a's copies on atlas: %v", names)
	}
	// the hub's group stops only the compose services its receive block names
	got, _ = fenceCopies(m, "b", "heracles", "/h", docker)(context.Background())
	if len(got) != 1 || got[0].String() != "hub/hub-support" {
		t.Errorf("b's copies on heracles: %v", got)
	}
}

func loadManifestFromString(s string) (*manifest.Manifest, error) {
	m, err := manifest.Parse(strings.NewReader(s))
	if err != nil {
		return nil, err
	}
	return m, m.Validate()
}

// What the host that holds the group answers a fence that asks it right before a stop, by this build and by one that says nothing of its copies.
func TestTheFenceAsksTheHostThatHoldsTheGroup(t *testing.T) {
	m, _ := tierRig(t)
	answer, code := "", http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		fmt.Fprint(w, answer)
	}))
	defer srv.Close()
	old := peerBase
	peerBase = func(manifest.Host) string { return srv.URL }
	defer func() { peerBase = old }()
	ask := fenceAsk(m, "c")
	for name, c := range map[string]struct {
		answer string
		code   int
		spared string // "" for: the copies here are stopped
	}{
		"it serves":                         {`{"host":"heracles","markers":[{"group":"c","present":true,"copies":"running"}]}`, 200, ""},
		"its copies are stopped":            {`{"host":"heracles","markers":[{"group":"c","present":true,"copies":"stopped"}]}`, 200, "none of its copies runs"},
		"its Docker does not answer":        {`{"host":"heracles","markers":[{"group":"c","present":true,"copies":"unknown"}]}`, 200, ""},
		"a build that says nothing of them": {`{"host":"heracles","markers":[{"group":"c","present":true}]}`, 200, ""},
		"its marker is gone":                {`{"host":"heracles","markers":[{"group":"a","present":true},{"group":"c","present":false}]}`, 200, "does not hold"},
		"superseded":                        {`{"host":"heracles","markers":[{"group":"c","present":false,"superseded":"atlas"}]}`, 200, "does not hold"},
		"it does not know of the group yet": {`{"host":"heracles","markers":[{"group":"a","present":true}]}`, 200, "cannot be asked"},
		"another host's answer":             {`{"host":"atlas","markers":[{"group":"c","present":true,"copies":"running"}]}`, 200, "cannot be asked"},
		"an error":                          {`no`, 503, "cannot be asked"},
	} {
		answer, code = c.answer, c.code
		said, err := ask(context.Background(), "heracles")
		if why := fence.Spare("heracles", said, err); (why == "") != (c.spared == "") || !strings.Contains(why, c.spared) {
			t.Errorf("%s: %q", name, why)
		}
	}
}

func TestFenceStopStopsOnlyTheGivenCopiesAndReportsFailures(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir)
	logFile := filepath.Join(t.TempDir(), "docker.log")
	dirA := filepath.Join(home, "docker/a")
	dirB := filepath.Join(home, "docker/b")
	dirFail := filepath.Join(home, "docker/fail")
	for _, d := range []string{dirA, dirB, dirFail} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
printf '%s|%s\n' "$PWD" "$*" >> "` + logFile + `"
if [ "$PWD" = "` + dirFail + `" ]; then
  echo "stop failed" >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	copies := []fence.Copy{
		{Service: "b", Dir: dirB, Compose: "b1"},
		{Service: "a", Dir: dirA, Compose: "a1"},
		{Service: "a", Dir: dirA, Compose: "a2"},
	}
	if err := fenceStop(context.Background(), copies); err != nil {
		t.Fatalf("fenceStop: %v", err)
	}
	b, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	want := dirA + "|compose stop a1 a2\n" + dirB + "|compose stop b1\n"
	if string(b) != want {
		t.Errorf("fenceStop log:\ngot:\n%s\nwant:\n%s", string(b), want)
	}

	// Failure in one directory still attempts the rest and returns the error.
	_ = os.WriteFile(logFile, nil, 0o644)
	err = fenceStop(context.Background(), []fence.Copy{
		{Service: "fail", Dir: dirFail, Compose: "f1"},
		{Service: "a", Dir: dirA, Compose: "a1"},
	})
	if err == nil || !strings.Contains(err.Error(), "stop failed") {
		t.Errorf("expected error mentioning stop failed, got: %v", err)
	}
	b, _ = os.ReadFile(logFile)
	if !strings.Contains(string(b), dirA+"|compose stop a1") {
		t.Errorf("expected dirA to still be stopped on dirFail error, got: %s", string(b))
	}
}

func TestFenceDryRunStopsNothingAndOnStopsOnlyTheGroupsServices(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir)
	logFile := filepath.Join(t.TempDir(), "docker.log")
	writeFakeDocker(t, binDir, logFile)
	for _, d := range []string{"docker/gitea", "docker/caddy"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	m, err := loadManifestFromString(`version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles], fence: dry-run}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  caddy: {compose: docker/caddy, home: atlas}
`)
	if err != nil {
		t.Fatal(err)
	}

	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	_ = db.SetPlacement(context.Background(), state.Placement{Group: "a", Owner: "heracles", Epoch: 2, Since: now.Add(-10 * time.Minute)})
	_ = db.SetBackupWord(context.Background(), state.GroupMarker{Group: "a", Host: "heracles", Present: true, Seen: now}, true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"host":"heracles","markers":[{"group":"a","present":true,"copies":"running"}]}`)
	}))
	defer srv.Close()
	oldBase := peerBase
	peerBase = func(manifest.Host) string { return srv.URL }
	defer func() { peerBase = oldBase }()

	docker := fakeContainers{cts: []dockeract.Container{
		labelled("gitea", "running", filepath.Join(home, "docker/gitea"), "gitea"),
		labelled("caddy", "running", filepath.Join(home, "docker/caddy"), "caddy"),
	}}

	// Dry-run stops nothing.
	f := fenceFor(m, "a", "atlas", home, db, docker, nil)
	if _, err := f.Check(context.Background()); err != nil {
		t.Fatalf("dry-run Check: %v", err)
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		t.Errorf("dry-run should not invoke docker, log exists")
	}

	// Mode on stops only group a's gitea, never caddy.
	g := m.FailoverGroups["a"]
	g.Fence = fence.ModeOn
	m.FailoverGroups["a"] = g
	f = fenceFor(m, "a", "atlas", home, db, docker, nil)
	if _, err := f.Check(context.Background()); err != nil {
		t.Fatalf("on Check: %v", err)
	}
	b, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("expected docker log: %v", err)
	}
	want := filepath.Join(home, "docker/gitea") + "|compose stop gitea\n"
	if string(b) != want {
		t.Errorf("on Check stopped:\ngot:\n%s\nwant:\n%s", string(b), want)
	}
}
