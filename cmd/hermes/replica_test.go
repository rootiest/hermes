// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const replicaManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, edge: true}
  heracles: {tailnet: 100.64.0.2, role: witness}
  prometheus: {tailnet: 100.64.0.3, role: worker}
services:
  tinyauth:
    compose: docker/tinyauth
    home: atlas
    fallbacks: [heracles]
    data: [{path: docker/tinyauth/data/tinyauth.db, kind: sqlite}]
    replica: {mode: dry-run, schedule: "every 7m", stamp: docker/.standby/snap/STAMP}
  gitea:
    compose: docker/gitea
    home: atlas
    fallbacks: [heracles]
    data:
      - {path: docker/gitea/data/gitea/gitea.db, kind: sqlite}
      - {path: docker/gitea/data, kind: files}
      - {path: data.sqlite, kind: sqlite, volume: some_volume}
    replica: {mode: on, schedule: "daily 03:00"}
  twins:
    compose: docker/twins
    home: atlas
    fallbacks: [heracles]
    data: [{path: docker/a/x.db, kind: sqlite}, {path: docker/b/x.db, kind: sqlite}]
    replica: {mode: on, schedule: "every 5m"}
  filesonly:
    compose: docker/filesonly
    home: atlas
    fallbacks: [heracles]
    data: [{path: docker/filesonly/data, kind: files}]
    replica: {mode: on, schedule: "every 5m"}
  switchedoff:
    compose: docker/off
    home: atlas
    fallbacks: [heracles]
    data: [{path: docker/off/o.db, kind: sqlite}]
    replica: {mode: "off", schedule: "every 5m"}
  notreplicated:
    compose: docker/plain
    home: atlas
    data: [{path: docker/plain/p.db, kind: sqlite}]
  elsewhere:
    compose: docker/elsewhere
    home: prometheus
    data: [{path: docker/elsewhere/e.db, kind: sqlite}]
`

func TestReplicaOwnerForBuildsWhatThisHostSnapshots(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(replicaManifest))
	if err != nil {
		t.Fatal(err)
	}
	// the manifest above gives a service fallbacks it does not declare data for; only parse matters here
	home := "/home/u"
	o, skipped := replicaOwnerFor(m, "atlas", home, "/out")
	if o == nil || len(o.Services) != 3 {
		t.Fatalf("services (a service with only files is served as a tree now): %+v", o)
	}
	by := map[string]int{}
	for i, s := range o.Services {
		by[s.Name] = i
	}
	g, ti := o.Services[by["gitea"]], o.Services[by["tinyauth"]]
	if len(g.Subjects) != 1 || g.Subjects[0].Name != "gitea.db" || g.Subjects[0].Src != filepath.Join(home, "docker/gitea/data/gitea/gitea.db") {
		t.Errorf("only the SQLite file outside a volume is snapshotted: %+v", g.Subjects)
	}
	if len(g.Trees) != 1 || g.Trees[0].Name != "data" || g.Trees[0].Root != filepath.Join(home, "docker/gitea/data") {
		t.Errorf("the files data is a tree: %+v", g.Trees)
	}
	if g.Stamp != "" || g.Every != defaultReplicaEvery || len(g.To) != 1 || g.To[0] != "heracles" {
		t.Errorf("a daily schedule is not an interval, so the default applies: %+v", g)
	}
	if ti.Stamp != filepath.Join(home, "docker/.standby/snap/STAMP") || ti.Every != 7*time.Minute {
		t.Errorf("stamp and interval from the manifest: %+v", ti)
	}
	if o.Out != "/out" {
		t.Errorf("out: %s", o.Out)
	}
	joined := strings.Join(skipped, " | ")
	for _, want := range []string{"twins: two databases or two trees are called the same"} {
		if !strings.Contains(joined, want) {
			t.Errorf("skipped lacks %q: %s", want, joined)
		}
	}
	for _, not := range []string{"switchedoff", "notreplicated", "elsewhere"} {
		for _, s := range o.Services {
			if s.Name == not {
				t.Errorf("%s must not be snapshotted here", not)
			}
		}
		if strings.Contains(joined, not) {
			t.Errorf("%s is not this host's business, so not even a skip note: %s", not, joined)
		}
	}
	// Another host holds nothing, and a fallback does not snapshot for itself.
	if o, _ := replicaOwnerFor(m, "heracles", home, "/out"); o != nil {
		t.Errorf("a fallback snapshots nothing: %+v", o)
	}
	if o, _ := replicaOwnerFor(m, "prometheus", home, "/out"); o != nil {
		t.Errorf("a host with no replica block: %+v", o)
	}
}

const fallbackManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, edge: true}
  heracles: {tailnet: 100.64.0.2, role: witness}
services:
  tinyauth:
    compose: docker/tinyauth
    home: atlas
    fallbacks: [heracles]
    data: [{path: docker/tinyauth/data/tinyauth.db, kind: sqlite, volatile: [sessions]}]
    replica: {schedule: "every 7m", stamp: docker/.standby/snap/STAMP, installed_stamp: docker/standby/LAST_SNAPSHOT}
  kutt:
    compose: docker/kutt
    home: atlas
    fallbacks: [heracles]
    data:
      - {path: data.sqlite, kind: sqlite, volume: kutt_db}
      - {path: docker/kutt/x.db, kind: sqlite, standby: docker/kutt/standby-data/db/x.db}
    replica: {mode: on, schedule: "daily 03:00"}
  supportdesk:
    compose: docker/hub
    live: [atlas, heracles]
    data: [{path: docker/hub/data/support/support.db, kind: sqlite}]
    replica: {mode: dry-run, schedule: "every 5m", from: heracles, to: [atlas]}
  switchedoff:
    compose: docker/off
    home: atlas
    fallbacks: [heracles]
    data: [{path: docker/off/o.db, kind: sqlite}]
    replica: {mode: "off", schedule: "every 5m"}
  filesonly:
    compose: docker/f
    home: atlas
    fallbacks: [heracles]
    data: [{path: docker/f/data, kind: files, exclude: ["*.tar.gz"]}]
    replica: {mode: on, schedule: "every 5m", max_gb: 4}
`

func TestReplicaFallbackForBuildsWhatThisHostComparesWithTheOldPull(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(fallbackManifest))
	if err != nil {
		t.Fatal(err)
	}
	home := "/home/u"
	f := replicaFallbackFor(m, "heracles", home)
	if f == nil || len(f.Services) != 3 {
		t.Fatalf("services (a files-only service is compared as a tree now): %+v", f)
	}
	by := map[string]int{}
	for i, s := range f.Services {
		by[s.Name] = i
	}
	ti, k := f.Services[by["tinyauth"]], f.Services[by["kutt"]]
	if ti.Mode != manifest.ModeDryRun || ti.Every != 7*time.Minute || ti.OwnerURL != "http://100.64.0.1:8421" {
		t.Errorf("defaults: %+v", ti)
	}
	if ti.InstalledStamp != filepath.Join(home, "docker/standby/LAST_SNAPSHOT") {
		t.Errorf("installed stamp: %s", ti.InstalledStamp)
	}
	if len(ti.Subjects) != 1 || ti.Subjects[0].Name != "tinyauth.db" || ti.Subjects[0].Standby != filepath.Join(home, "docker/tinyauth/data/tinyauth.db") ||
		len(ti.Subjects[0].Volatile) != 1 || ti.Subjects[0].Volatile[0] != "sessions" {
		t.Errorf("a database compared with the old pull's copy at the same path: %+v", ti.Subjects)
	}
	if k.Mode != manifest.ModeOn || len(k.Subjects) != 1 || k.Subjects[0].Name != "x.db" || k.Subjects[0].Standby != filepath.Join(home, "docker/kutt/standby-data/db/x.db") {
		t.Errorf("a standby path overrides, a volume is left for later: %+v", k)
	}
	if fo := f.Services[by["filesonly"]]; len(fo.Subjects) != 0 || len(fo.Trees) != 1 || fo.Trees[0].Name != "data" || fo.Trees[0].Standby != filepath.Join(home, "docker/f/data") ||
		len(fo.Trees[0].Excludes) != 1 || fo.Trees[0].Excludes[0] != "*.tar.gz" || fo.MaxBytes != 4<<30 {
		t.Errorf("a tree: its standby copy, its excludes and the byte bound from max_gb: %+v", fo)
	}
	for _, s := range f.Services {
		if s.Name == "switchedoff" || s.Name == "supportdesk" {
			t.Errorf("%s is not this host's to compare", s.Name)
		}
	}
	// The owner compares nothing, and the other direction works for a service that runs live on both.
	if f := replicaFallbackFor(m, "atlas", home); f == nil || len(f.Services) != 1 || f.Services[0].Name != "supportdesk" ||
		f.Services[0].OwnerURL != "http://100.64.0.2:8421" || f.Services[0].Mode != manifest.ModeDryRun {
		t.Errorf("atlas keeps the support desk database from heracles: %+v", f)
	}
	if f := replicaFallbackFor(m, "nobody", home); f != nil {
		t.Errorf("a host that is nobody's fallback: %+v", f)
	}
}
