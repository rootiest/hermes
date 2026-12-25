// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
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
