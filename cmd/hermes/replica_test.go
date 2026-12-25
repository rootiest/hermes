// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"archive/tar"
	"bytes"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"os"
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
	o, skipped := replicaOwnerFor(m, "atlas", home, "/out", nil)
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
	if o, _ := replicaOwnerFor(m, "heracles", home, "/out", nil); o != nil {
		t.Errorf("a fallback snapshots nothing: %+v", o)
	}
	if o, _ := replicaOwnerFor(m, "prometheus", home, "/out", nil); o != nil {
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
    data: [{path: docker/tinyauth/data/tinyauth.db, kind: sqlite, volatile: [sessions], install_ignore: [usage]}]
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
	if ti.Mode != manifest.ModeDryRun || ti.Every != 7*time.Minute || ti.OwnerURL != "http://100.64.0.1:8421" || ti.Owner != "atlas" {
		t.Errorf("defaults: %+v", ti)
	}
	if ti.InstalledStamp != filepath.Join(home, "docker/standby/LAST_SNAPSHOT") {
		t.Errorf("installed stamp: %s", ti.InstalledStamp)
	}
	if len(ti.Subjects) != 1 || ti.Subjects[0].Name != "tinyauth.db" || ti.Subjects[0].Standby != filepath.Join(home, "docker/tinyauth/data/tinyauth.db") ||
		len(ti.Subjects[0].Volatile) != 1 || ti.Subjects[0].Volatile[0] != "sessions" ||
		len(ti.Subjects[0].InstallIgnore) != 1 || ti.Subjects[0].InstallIgnore[0] != "usage" {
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

const volumeManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, edge: true}
  heracles: {tailnet: 100.64.0.2, role: witness}
services:
  kutt:
    compose: docker/kutt
    home: atlas
    fallbacks: [heracles]
    data:
      - {path: data.sqlite, kind: sqlite, volume: kutt_db, container: kutt, standby: docker/kutt/standby-data/db/data.sqlite}
      - {kind: files, volume: kutt_custom, container: kutt, standby: docker/kutt/standby-data/custom, exclude: ["*.bak"], ignore_mode: true}
      - {path: portainer.db, kind: boltdb, volume: portainer_data, container: portainer, standby: docker/portainer/standby-data/portainer.db}
    replica: {mode: dry-run, schedule: "every 5m", stamp: docker/.standby/snap/STAMP, installed_stamp: docker/standby/LAST_SNAPSHOT}
`

func dbBytes(t *testing.T) []byte {
	t.Helper()
	p := mkSQLite(t, "v.db", `CREATE TABLE links (id INTEGER, url)`, `INSERT INTO links VALUES (1,'https://a.test'),(2,'https://b.test')`)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func customTar(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	at := time.Date(2026, 10, 14, 8, 4, 0, 0, time.UTC)
	w.WriteHeader(&tar.Header{Name: "custom/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: at})
	w.WriteHeader(&tar.Header{Name: "custom/css/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: at})
	w.WriteHeader(&tar.Header{Name: "custom/css/a.css", Typeflag: tar.TypeReg, Mode: 0o644, Size: 6, ModTime: at})
	w.Write([]byte("body{}"))
	w.Close()
	return b.Bytes()
}

func TestTheOwnerReadsRootOnlyVolumesThroughTheirContainer(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(volumeManifest))
	if err != nil {
		t.Fatal(err)
	}
	// Without Docker the volumes cannot be read and the service says so.
	if o, skipped := replicaOwnerFor(m, "atlas", "/home/u", t.TempDir(), nil); o != nil || !strings.Contains(strings.Join(skipped, " "), "kutt_db cannot be read here") {
		t.Errorf("no Docker: %v %v", o, skipped)
	}
	fake := &dockeract.Fake{
		Mounts:        map[string]map[string]string{"kutt": {"kutt_db": "/var/lib/kutt", "kutt_custom": "/kutt/custom"}},
		Files:         map[string][]byte{"kutt:/var/lib/kutt/data.sqlite": dbBytes(t)},
		Archives:      map[string][]byte{"kutt:/kutt/custom": customTar(t)},
		ContainerList: []dockeract.Container{{ID: "c1", Name: "kutt"}},
	}
	out := t.TempDir()
	o, skipped := replicaOwnerFor(m, "atlas", "/home/u", out, fake)
	if o == nil || len(o.Services) != 1 {
		t.Fatalf("%+v %v", o, skipped)
	}
	svc := o.Services[0]
	if len(svc.Subjects) != 1 || svc.Subjects[0].Name != "data.sqlite" || svc.Subjects[0].Fetch == nil || svc.Subjects[0].Src != "" {
		t.Errorf("the database in a volume is fetched, not read in place: %+v", svc.Subjects)
	}
	if len(svc.Trees) != 1 || svc.Trees[0].Name != "kutt_custom" || svc.Trees[0].Source == nil || len(svc.Trees[0].Excludes) != 1 {
		t.Errorf("a whole volume is a tree named after it: %+v", svc.Trees)
	}
	if joined := strings.Join(skipped, " "); strings.Contains(joined, "portainer") {
		t.Errorf("a boltdb volume is not replicated in M3 and is not even reported: %s", joined)
	}
	// The fetch gives a database copy; the tree source gives a scratch directory with the extracted files.
	dst := filepath.Join(t.TempDir(), "raw.db")
	if err := svc.Subjects[0].Fetch(t.Context(), dst); err != nil {
		t.Fatal(err)
	}
	d, err := replicate.Digest(t.Context(), dst, time.Second)
	if err != nil || d.Tables["links"].Rows != 2 {
		t.Errorf("%+v %v", d, err)
	}
	root, err := svc.Trees[0].Source(t.Context())
	if err != nil || root != filepath.Join(out, "kutt", "volumes", "kutt_custom") {
		t.Fatalf("%q %v", root, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "css", "a.css")); err != nil || string(b) != "body{}" {
		t.Errorf("the archive is extracted into the scratch copy: %q %v", b, err)
	}
	// Refreshing replaces the copy as a whole.
	if _, err := svc.Trees[0].Source(t.Context()); err != nil {
		t.Errorf("a second refresh: %v", err)
	}
	// A container that is gone is an error for that subject, not a crash.
	delete(fake.Mounts, "kutt")
	if err := svc.Subjects[0].Fetch(t.Context(), dst); err == nil {
		t.Error("the volume is not mounted in any container")
	}
	if _, err := svc.Trees[0].Source(t.Context()); err == nil {
		t.Error("nor for the tree")
	}
	// The fallback names the same things and compares them with the old pull's copies.
	f := replicaFallbackFor(m, "heracles", "/home/u")
	if f == nil || len(f.Services) != 1 {
		t.Fatalf("%+v", f)
	}
	fs := f.Services[0]
	if len(fs.Subjects) != 1 || fs.Subjects[0].Name != "data.sqlite" || fs.Subjects[0].Standby != "/home/u/docker/kutt/standby-data/db/data.sqlite" {
		t.Errorf("%+v", fs.Subjects)
	}
	if len(fs.Trees) != 1 || fs.Trees[0].Name != "kutt_custom" || fs.Trees[0].Standby != "/home/u/docker/kutt/standby-data/custom" || fs.Trees[0].Excludes[0] != "*.bak" || !fs.Trees[0].IgnoreMode {
		t.Errorf("%+v", fs.Trees)
	}
}

func TestShadowSubjectsAreNamedAsTheRunsAreRecorded(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(fallbackManifest))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]time.Duration{}
	for _, s := range shadowSubjects(replicaFallbackFor(m, "heracles", "/home/u"), "Heracles") {
		got[s.Service+"/"+s.Subject] = s.Every
	}
	for key, every := range map[string]time.Duration{"tinyauth/tinyauth.db": 7 * time.Minute, "kutt/x.db": 5 * time.Minute, "filesonly/data/": 5 * time.Minute} {
		if got[key] != every {
			t.Errorf("%s: %v, want %v (all: %v)", key, got[key], every, got)
		}
	}
	if len(got) != 3 {
		t.Errorf("a tree's name ends in a slash, as replica_runs has it: %v", got)
	}
}

func TestJoinDriftSkipsNilSources(t *testing.T) {
	one := func() []catalog.Drift { return []catalog.Drift{{Code: "a"}} }
	two := func() []catalog.Drift { return []catalog.Drift{{Code: "b"}, {Code: "c"}} }
	got := joinDrift(one, nil, two)()
	if len(got) != 3 || got[0].Code != "a" || got[2].Code != "c" {
		t.Errorf("%+v", got)
	}
	if len(joinDrift(nil, nil)()) != 0 {
		t.Error("nothing in, nothing out")
	}
}
