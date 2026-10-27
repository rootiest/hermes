// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package backupjob

import (
	"reflect"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// fleet is today's shape (2026-10-26): group a on Atlas (Heracles its backup), b the support desk on Heracles (Atlas), c Gitea on Prometheus
// (Heracles, then Atlas), a drill group, a backup of a service in no group, and the hub's status history, which stays.
const fleet = `
version: 1
hosts:
  atlas:
    tailnet: 100.64.0.1
    role: worker
    promoted_marker: docker/failover/PROMOTED-REV
    backup_reports: docker/restic/stage/reports
    backups:
      - {id: vault, report: docker/restic/stage/reports/vault.json, service: vaultwarden}
      - {id: links, report: docker/restic/stage/reports/links.json, service: kutt}
      - {id: wakapi, report: docker/restic/stage/reports/wakapi.json, service: wakapi}
  heracles:
    tailnet: 100.64.0.2
    role: witness
    promoted_marker: docker/standby/PROMOTED
    backup_reports: docker/restic/stage/reports
    backups:
      - {id: status, report: docker/restic/stage/reports/status.json, service: hub, stays: true}
      - {id: support, report: docker/restic/stage/reports/support.json, service: hub, paths: [docker/hub/data/support]}
  prometheus:
    tailnet: 100.64.0.3
    role: worker
    backups:
      - {id: git, report: docker/restic/stage/reports/git.json, service: gitea}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas]}
  c: {home: prometheus, backups: [heracles, atlas], marker: docker/failover/PROMOTED-C}
  d: {home: atlas, backups: [heracles], drill: true, marker: docker/failover/PROMOTED-DRILL}
services:
  vaultwarden: {compose: docker/vaultwarden, home: atlas, fallbacks: [heracles], failover: a}
  kutt: {compose: docker/kutt, compose_on: {heracles: docker/kutt-standby}, home: atlas, fallbacks: [heracles], failover: a}
  wakapi: {compose: docker/wakapi, home: atlas, failover: none}
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b}
  gitea: {compose: docker/gitea, home: prometheus, fallbacks: [heracles, atlas], failover: c}
  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}
`

func parse(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(fleet))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

func add(id string, dirs ...string) Line { return Line{Add: true, ID: id, Dirs: dirs} }
func skip(id string) Line                { return Line{ID: id} }

func TestEveryGroupHomeAddsAndSkipsNothing(t *testing.T) {
	m := parse(t)
	home := map[string]string{"a": "atlas", "b": "heracles", "c": "prometheus", "d": "atlas"}
	for _, self := range []string{"atlas", "heracles", "prometheus"} {
		if got := Lines(m, self, "/home/r", home); len(got) != 0 {
			t.Errorf("%s with every group home: %+v", self, got)
		}
	}
}

func TestAPromotedGroupIsBackedUpWhereItIsServed(t *testing.T) {
	m := parse(t)
	owners := map[string]string{"a": "heracles", "b": "heracles", "c": "prometheus"}
	// Heracles serves group a: Vaultwarden from its compose directory, Kutt from its own (compose_on); wakapi is in no group, and stays home
	want := []Line{add("vault", "/home/r/docker/vaultwarden"), add("links", "/home/r/docker/kutt-standby")}
	if got := Lines(m, "heracles", "/home/r", owners); !reflect.DeepEqual(got, want) {
		t.Errorf("heracles: %+v, want %+v", got, want)
	}
	// Atlas, the home, writes no report for them; it reports wakapi as always
	if got := Lines(m, "atlas", "/home/r", owners); !reflect.DeepEqual(got, []Line{skip("vault"), skip("links")}) {
		t.Errorf("atlas: %+v", got)
	}
	if got := Lines(m, "prometheus", "/home/r", owners); len(got) != 0 {
		t.Errorf("prometheus has nothing to do with group a: %+v", got)
	}
}

func TestTheSupportDeskMovesAndTheStatusHistoryStays(t *testing.T) {
	m := parse(t)
	owners := map[string]string{"a": "atlas", "b": "atlas", "c": "prometheus"}
	if got := Lines(m, "atlas", "/home/r", owners); !reflect.DeepEqual(got, []Line{add("support", "/home/r/docker/hub/data/support")}) {
		t.Errorf("atlas serving b: %+v", got)
	}
	if got := Lines(m, "heracles", "/home/r", owners); !reflect.DeepEqual(got, []Line{skip("support")}) {
		t.Errorf("heracles, b away: %+v", got)
	}
}

func TestGiteaOnItsSecondBackup(t *testing.T) {
	m := parse(t)
	owners := map[string]string{"a": "atlas", "b": "heracles", "c": "atlas"}
	if got := Lines(m, "atlas", "/home/r", owners); !reflect.DeepEqual(got, []Line{add("git", "/home/r/docker/gitea")}) {
		t.Errorf("atlas serving c: %+v", got)
	}
	if got := Lines(m, "heracles", "/home/r", owners); len(got) != 0 {
		t.Errorf("heracles, the first backup, does not serve c: %+v", got)
	}
	if got := Lines(m, "prometheus", "/home/r", owners); !reflect.DeepEqual(got, []Line{skip("git")}) {
		t.Errorf("prometheus, c away: %+v", got)
	}
}

// An unknown owner says nothing: the job runs as it is written. A drill group's backups never move (none are listed here, but the drill
// service has none to move either way).
func TestAnUnknownOwnerChangesNothing(t *testing.T) {
	m := parse(t)
	for _, owners := range []map[string]string{nil, {"a": "", "b": "", "c": ""}} {
		for _, self := range []string{"atlas", "heracles", "prometheus"} {
			if got := Lines(m, self, "/home/r", owners); len(got) != 0 {
				t.Errorf("%s with owners %v: %+v", self, owners, got)
			}
		}
	}
}

func TestMovingIsAGroupBackupThatDoesNotStay(t *testing.T) {
	m := parse(t)
	for _, c := range []struct {
		b     manifest.Backup
		group string
	}{
		{manifest.Backup{ID: "vault", Service: "vaultwarden"}, "a"},
		{manifest.Backup{ID: "support", Service: "hub"}, "b"},
		{manifest.Backup{ID: "status", Service: "hub", Stays: true}, ""},
		{manifest.Backup{ID: "wakapi", Service: "wakapi"}, ""},
		{manifest.Backup{ID: "drill", Service: "drill"}, ""},
		{manifest.Backup{ID: "home"}, ""},
	} {
		if g, ok := Moving(m, c.b); g != c.group || ok != (c.group != "") {
			t.Errorf("%s: %q %v, want %q", c.b.ID, g, ok, c.group)
		}
	}
}

func TestTheBackupsOfAGroupPublishTheirMovingReports(t *testing.T) {
	m := parse(t)
	rep := func(id string) Report {
		return Report{ID: id, Path: "/home/r/docker/restic/stage/reports/" + id + ".json"}
	}
	// Heracles backs up groups a and c; its own status and support are its own backups, published as before
	if got := Published(m, "heracles", "/home/r"); !reflect.DeepEqual(got, []Report{rep("vault"), rep("links"), rep("git")}) {
		t.Errorf("heracles: %+v", got)
	}
	// Atlas backs up b (the desk, not the status history) and c
	if got := Published(m, "atlas", "/home/r"); !reflect.DeepEqual(got, []Report{rep("support"), rep("git")}) {
		t.Errorf("atlas: %+v", got)
	}
	// Prometheus has no backup_reports: it publishes only its own
	if got := Published(m, "prometheus", "/home/r"); got != nil {
		t.Errorf("prometheus: %+v", got)
	}
}

func TestJobFiles(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(`
version: 1
hosts:
  atlas:
    tailnet: 100.64.0.1
    role: witness
    backup_job:
      paths: [docker, {path: /var/lib/docker/volumes/caddy_data/_data, ro: true}]
      excludes: [/home/u/docker/restic, "/home/u/docker/x/**/Code Cache", "*.log"]
    backups:
      - {id: vault, report: docker/restic/stage/reports/vault.json, paths: [docker/vaultwarden]}
      - {id: wakapi, report: docker/restic/stage/reports/wakapi.json, paths: [docker/wakapi], dumps: [wakapi-db.sql]}
  heracles: {tailnet: 100.64.0.2, role: worker}
services:
  x: {compose: docker/x, home: atlas}
`))
	if err != nil {
		t.Fatal(err)
	}
	f, err := JobFiles(m, "atlas", "/home/u")
	if err != nil {
		t.Fatal(err)
	}
	want := Files{
		Paths:    []string{"/home/u/docker", "/var/lib/docker/volumes/caddy_data/_data"},
		Mounts:   []string{"/home/u/docker", "/var/lib/docker/volumes/caddy_data/_data:ro"},
		Excludes: []string{"/home/u/docker/restic", "/home/u/docker/x/**/Code Cache", "*.log"},
		Services: []string{"vault /home/u/docker/vaultwarden", "wakapi /home/u/docker/wakapi /stage/dumps/wakapi-db.sql"},
	}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("JobFiles:\n got %+v\nwant %+v", f, want)
	}
	if _, err := JobFiles(m, "heracles", "/home/u"); err == nil {
		t.Error("a host with no backup_job has no job files")
	}
}
