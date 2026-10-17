// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var now0 = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

const ciRepo = "git.rootiest.dev/rootiest/"

func pruneSet() PruneSettings {
	return PruneSettings{CIImageTags: []string{ciRepo + "*-ci"}, Dangling: true, BuildCacheOlderThan: 168 * time.Hour}
}

func tooling(patterns ...string) func() ([]neverEntry, []string) {
	return func() ([]neverEntry, []string) {
		var e []neverEntry
		for _, p := range patterns {
			e = append(e, neverEntry{p, "tooling_images"})
		}
		return e, nil
	}
}

// atlasLike is an engine shaped like Atlas on 2026-10-16: per-commit CI tags beside :latest, helper images no container uses, dangling images,
// build cache of every age.
func atlasLike() *dockeract.Fake {
	return &dockeract.Fake{
		Now: func() time.Time { return now0 },
		ImageList: []dockeract.Image{
			{ID: "sha256:aa", Tags: []string{ciRepo + "hermes-ci:cb29788c", ciRepo + "hermes-ci:latest"}, Size: 1000}, // one image, two tags
			{ID: "sha256:bb", Tags: []string{ciRepo + "rootiest-hub-ci:abc123"}, Size: 2000},                          // an old per-commit tag
			{ID: "sha256:cc", Tags: []string{ciRepo + "rootiest-hub-ci:latest"}, Size: 2100},                          // :latest stays
			{ID: "sha256:dd", Tags: []string{"restic-backup:latest"}, Size: 500},                                      // helper no container uses
			{ID: "sha256:ee", Tags: []string{"standby-sqlite:1.0"}, Size: 400},                                        // helper, pinned tag
			{ID: "sha256:ff", Size: 300},                                                           // dangling
			{ID: "sha256:99", Size: 50},                                                            // dangling but an exited container uses it
			{ID: "sha256:88", Digests: []string{"alpine@sha256:1"}, Size: 40},                      // only a digest remains: dangling to Docker too
			{ID: "sha256:77", Tags: []string{ciRepo + "old-ci:1", ciRepo + "old-ci:2"}, Size: 700}, // a running container uses it
			{ID: "sha256:66", Tags: []string{ciRepo + "job-ci:x"}, Size: 800},                      // used by a running container
			{ID: "sha256:55", Tags: []string{"other.example/foo-ci:1"}, Size: 100},                 // another registry
		},
		ContainerList: []dockeract.Container{
			{ID: "c1", Name: "old-job", ImageID: "sha256:99", State: "exited"},
			{ID: "c2", Name: "runner", ImageID: "sha256:77", State: "running"},
			{ID: "c3", Name: "job", ImageID: "sha256:66", State: "running"},
		},
		Cache: []dockeract.CacheRecord{
			{ID: "k1", Size: 10, LastUsed: now0.Add(-200 * time.Hour)},
			{ID: "k2", Size: 20, LastUsed: now0.Add(-2 * time.Hour)},
			{ID: "k3", Size: 30, InUse: true, LastUsed: now0.Add(-900 * time.Hour)},
			{ID: "k4", Size: 4}, // never used
		},
	}
}

func prune(f *dockeract.Fake, set PruneSettings, static func() ([]neverEntry, []string)) *Prune {
	return &Prune{Docker: f, Set: set, Static: static, Now: func() time.Time { return now0 }}
}

func ids(p Plan) []string {
	var out []string
	for _, it := range p.Items {
		out = append(out, it.Kind+" "+it.ID)
	}
	return out
}

func TestPruneMatchesTheBashScripts(t *testing.T) {
	// ci-prune.sh: `docker images --filter reference=git.rootiest.dev/rootiest/*-ci | grep -v :latest | xargs docker rmi` (Docker refuses images in use),
	// `docker image prune -f` (dangling: no tags, no digests, no container), `docker builder prune -af --filter until=168h`.
	f := atlasLike()
	p := prune(f, pruneSet(), tooling("restic-backup", "restic-ha", "failback-rsync", "standby-sqlite"))
	plan, err := p.Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"build-cache k1", "build-cache k4",
		"image " + ciRepo + "hermes-ci:cb29788c",
		"image " + ciRepo + "old-ci:1",
		"image " + ciRepo + "rootiest-hub-ci:abc123",
		"image sha256:88",
		"image sha256:ff",
	}
	if !reflect.DeepEqual(ids(plan), want) {
		t.Fatalf("plan:\n got  %v\n want %v", ids(plan), want)
	}
	byID := map[string]Item{}
	for _, it := range plan.Items {
		byID[it.ID] = it
	}
	if byID[ciRepo+"hermes-ci:cb29788c"].Bytes != 0 || !strings.Contains(byID[ciRepo+"hermes-ci:cb29788c"].Reason, "untag only") {
		t.Errorf("a tag whose image keeps :latest frees nothing: %+v", byID[ciRepo+"hermes-ci:cb29788c"])
	}
	if byID[ciRepo+"old-ci:1"].Bytes != 0 || !strings.Contains(byID[ciRepo+"old-ci:1"].Reason, "untag only") {
		t.Errorf("an image a container uses keeps one tag: %+v", byID[ciRepo+"old-ci:1"])
	}
	if byID[ciRepo+"rootiest-hub-ci:abc123"].Bytes != 2000 || byID["sha256:ff"].Bytes != 300 {
		t.Errorf("the size is freed when the image goes: %+v %+v", byID[ciRepo+"rootiest-hub-ci:abc123"], byID["sha256:ff"])
	}
	if plan.Bytes() != 10+4+2000+40+300 {
		t.Errorf("total: %d", plan.Bytes())
	}
	if !strings.Contains(plan.Note, "3 left alone because a container uses them") {
		t.Errorf("the note says what was left alone (old-ci's last tag, job-ci, dangling 99): %q", plan.Note)
	}

	out, err := p.Apply(bg, plan)
	if err != nil {
		t.Fatal(err)
	}
	for i, o := range out {
		if o.State != state.ItemDone {
			t.Errorf("%s: %+v", plan.Items[i].ID, o)
		}
	}
	// What is left is exactly what the scripts leave.
	var left []string
	for _, im := range f.ImageList {
		left = append(left, im.ID+" "+strings.Join(im.Tags, ","))
	}
	sort.Strings(left)
	wantLeft := []string{
		"sha256:55 other.example/foo-ci:1",
		"sha256:66 " + ciRepo + "job-ci:x",
		"sha256:77 " + ciRepo + "old-ci:2",
		"sha256:99 ",
		"sha256:aa " + ciRepo + "hermes-ci:latest",
		"sha256:cc " + ciRepo + "rootiest-hub-ci:latest",
		"sha256:dd restic-backup:latest",
		"sha256:ee standby-sqlite:1.0",
	}
	if !reflect.DeepEqual(left, wantLeft) {
		t.Errorf("images left:\n got  %v\n want %v", left, wantLeft)
	}
	if len(f.Cache) != 2 || f.Cache[0].ID != "k2" || f.Cache[1].ID != "k3" {
		t.Errorf("build cache left: %+v", f.Cache)
	}
}

func TestPruneSettingsSelectWhatItMayRemove(t *testing.T) {
	f := atlasLike()
	// No CI patterns: no tag is ever planned. Dangling off: no untagged image. Cache age zero: no cache.
	plan, err := prune(f, PruneSettings{}, nil).Plan(bg)
	if err != nil || len(plan.Items) != 0 {
		t.Errorf("an empty setting removes nothing: %v %v", ids(plan), err)
	}
	plan, _ = prune(f, PruneSettings{Dangling: true}, nil).Plan(bg)
	if got := ids(plan); !reflect.DeepEqual(got, []string{"image sha256:88", "image sha256:ff"}) {
		t.Errorf("dangling only: %v", got)
	}
	plan, _ = prune(f, PruneSettings{CIImageTags: []string{ciRepo + "rootiest-*"}}, nil).Plan(bg)
	if got := ids(plan); !reflect.DeepEqual(got, []string{"image " + ciRepo + "rootiest-hub-ci:abc123"}) {
		t.Errorf("one repository pattern: %v", got)
	}
	plan, _ = prune(f, PruneSettings{BuildCacheOlderThan: 72 * time.Hour}, nil).Plan(bg)
	if got := ids(plan); !reflect.DeepEqual(got, []string{"build-cache k1", "build-cache k4"}) {
		t.Errorf("cache age: %v", got)
	}
	plan, _ = prune(f, PruneSettings{BuildCacheOlderThan: 1000 * time.Hour}, nil).Plan(bg)
	if got := ids(plan); !reflect.DeepEqual(got, []string{"build-cache k4"}) {
		t.Errorf("only the never-used record is older than 1000 h: %v", got)
	}
	s, err := PruneSettingsFrom(manifest.PruneConfig{})
	if err != nil || !s.Dangling || s.BuildCacheOlderThan != 168*time.Hour || len(s.CIImageTags) != 0 {
		t.Errorf("manifest defaults: %+v %v", s, err)
	}
	no := false
	s, _ = PruneSettingsFrom(manifest.PruneConfig{DanglingImages: &no, BuildCacheOlderThan: "72h", CIImageTags: []string{"a/b/*"}})
	if s.Dangling || s.BuildCacheOlderThan != 72*time.Hour || len(s.CIImageTags) != 1 {
		t.Errorf("manifest overrides: %+v", s)
	}
}

func TestTheNeverListAbortsThePlan(t *testing.T) {
	f := atlasLike()
	// A tooling entry that the CI pattern also matches is a bad setting: the run stops, naming the image, and nothing is removed.
	p := prune(f, pruneSet(), tooling(ciRepo+"rootiest-hub-ci"))
	plan, err := p.Plan(bg)
	if err == nil || len(plan.Items) != 0 || !strings.Contains(err.Error(), ciRepo+"rootiest-hub-ci:abc123") || !strings.Contains(err.Error(), "never-remove") {
		t.Fatalf("want an abort naming the image: %v %v", ids(plan), err)
	}
	// Through the runner it is a recorded failure and Apply is never reached.
	g := newRig(t, Entry{p, cfg(manifest.ModeOn)})
	run, _ := g.r.Run(bg, "prune", RunOptions{})
	if run.Status != state.StatusFailed || !strings.Contains(run.Error, "never-remove") || len(f.Called("Remove")) != 0 || len(f.Called("Prune")) != 0 {
		t.Errorf("%+v %v", run, f.Calls)
	}
	// An exact-tag entry (what a compose file gives) protects that tag, not the repository.
	p = prune(f, pruneSet(), func() ([]neverEntry, []string) {
		return []neverEntry{{ciRepo + "rootiest-hub-ci:keepme", "named by a compose file"}}, nil
	})
	if plan, err = p.Plan(bg); err != nil || len(plan.Items) == 0 {
		t.Errorf("another tag of the same repository is not protected: %v %v", ids(plan), err)
	}
	p = prune(f, pruneSet(), func() ([]neverEntry, []string) {
		return []neverEntry{{ciRepo + "rootiest-hub-ci:abc123", "named by a compose file"}}, nil
	})
	if _, err = p.Plan(bg); err == nil {
		t.Error("an exact tag a compose file names must stop the run when it would be planned")
	}
}

func TestUnresolvedComposeImagesAreReported(t *testing.T) {
	f := atlasLike()
	p := prune(f, pruneSet(), func() ([]neverEntry, []string) { return nil, []string{"${IMG} (svc)"} })
	plan, err := p.Plan(bg)
	if err != nil || !strings.Contains(plan.Note, "1 compose images use variables") || !strings.Contains(plan.Note, "${IMG} (svc)") {
		t.Errorf("%q %v", plan.Note, err)
	}
}

func TestApplyRechecksEachObject(t *testing.T) {
	f := atlasLike()
	p := prune(f, pruneSet(), tooling("restic-backup"))
	plan, err := p.Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	// Between plan and apply: a container starts using rootiest-hub-ci:abc123; the dangling image is deleted by someone else; a cache record is used again.
	f.ContainerList = append(f.ContainerList, dockeract.Container{ID: "c9", Name: "new", ImageID: "sha256:bb", State: "running"})
	f.ImageList = removeImage(f.ImageList, "sha256:ff")
	for i := range f.Cache {
		if f.Cache[i].ID == "k1" {
			f.Cache[i].InUse = true
		}
	}
	out, err := p.Apply(bg, plan)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Outcome{}
	for i, it := range plan.Items {
		got[it.ID] = out[i]
	}
	if o := got[ciRepo+"rootiest-hub-ci:abc123"]; o.State != state.ItemSkipped || !strings.Contains(o.Err, "protected now") {
		t.Errorf("an image that gained a container is skipped: %+v", o)
	}
	if o := got["sha256:ff"]; o.State != state.ItemSkipped || o.Err != "already gone" {
		t.Errorf("an image already gone is skipped: %+v", o)
	}
	if o := got["k1"]; o.State != state.ItemSkipped {
		t.Errorf("cache used again is skipped: %+v", o)
	}
	if o := got["k4"]; o.State != state.ItemDone {
		t.Errorf("k4: %+v", o)
	}
	if o := got[ciRepo+"hermes-ci:cb29788c"]; o.State != state.ItemDone {
		t.Errorf("an untag stays allowed: %+v", o)
	}
	for _, im := range f.ImageList {
		if im.ID == "sha256:bb" {
			return
		}
	}
	t.Error("the image the new container uses must still exist")
}

func removeImage(l []dockeract.Image, id string) []dockeract.Image {
	var out []dockeract.Image
	for _, im := range l {
		if im.ID != id {
			out = append(out, im)
		}
	}
	return out
}

func TestApplyErrorsAreFailuresAndInUseIsNot(t *testing.T) {
	f := atlasLike()
	p := prune(f, pruneSet(), nil)
	plan, _ := p.Plan(bg)
	f.Fail = map[string]error{
		"RemoveImage " + ciRepo + "old-ci:1":               fmt.Errorf("%w: raced", dockeract.ErrInUse),
		"RemoveImage " + ciRepo + "rootiest-hub-ci:abc123": fmt.Errorf("%w: gone", dockeract.ErrNotFound),
		"RemoveImage sha256:ff":                            errors.New("disk on fire"),
		"PruneBuildCache 168h0m0s":                         errors.New("buildkit down"),
	}
	out, err := p.Apply(bg, plan)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Outcome{}
	for i, it := range plan.Items {
		got[it.ID] = out[i]
	}
	if got[ciRepo+"old-ci:1"].State != state.ItemSkipped || got[ciRepo+"rootiest-hub-ci:abc123"].State != state.ItemSkipped {
		t.Errorf("in use and gone are skips: %+v %+v", got[ciRepo+"old-ci:1"], got[ciRepo+"rootiest-hub-ci:abc123"])
	}
	if o := got["sha256:ff"]; o.State != state.ItemFailed || o.Err != "disk on fire" {
		t.Errorf("anything else is a failure: %+v", o)
	}
	if got["k1"].State != state.ItemFailed || got["k4"].State != state.ItemFailed || !strings.Contains(got["k1"].Err, "buildkit down") {
		t.Errorf("a failed cache prune fails its records: %+v %+v", got["k1"], got["k4"])
	}
	if calls := f.Called("PruneBuildCache"); len(calls) != 1 {
		t.Errorf("one prune call for all cache records: %v", calls)
	}
}

// The never-list property: whatever the engine holds, a plan that is accepted never names, and an apply never removes, an image the list protects.
func TestPropertyNeverRemovesWhatIsProtected(t *testing.T) {
	rng := rand.New(rand.NewSource(20261016))
	pool := []string{
		ciRepo + "a-ci:1", ciRepo + "a-ci:2", ciRepo + "a-ci:latest", ciRepo + "b-ci:1", ciRepo + "b-ci:latest",
		"restic-backup:latest", "restic-backup:1", "standby-sqlite:1.0", "failback-rsync:latest", "nginx:1", "other.example/x-ci:1",
	}
	isTooling := func(tag string) bool {
		repo, _ := SplitRef(tag)
		return repo == "restic-backup" || repo == "standby-sqlite" || repo == "failback-rsync"
	}
	composeNamed := ciRepo + "b-ci:1" // a compose file runs exactly this tag
	pinned := "x@sha256:sha256:00"    // and another pins this digest
	aborted, accepted := 0, 0
	for iter := 0; iter < 400; iter++ {
		f := &dockeract.Fake{Now: func() time.Time { return now0 }}
		for i := 0; i < 1+rng.Intn(8); i++ {
			im := dockeract.Image{ID: fmt.Sprintf("sha256:%02d", i), Size: int64(1 + rng.Intn(100))}
			for _, t := range pool {
				if rng.Intn(5) == 0 {
					im.Tags = append(im.Tags, t)
				}
			}
			if rng.Intn(6) == 0 {
				im.Digests = []string{"x@sha256:" + im.ID}
			}
			f.ImageList = append(f.ImageList, im)
		}
		for i := 0; i < rng.Intn(4); i++ {
			if len(f.ImageList) == 0 {
				break
			}
			im := f.ImageList[rng.Intn(len(f.ImageList))]
			state := []string{"running", "exited", "created"}[rng.Intn(3)]
			f.ContainerList = append(f.ContainerList, dockeract.Container{ID: fmt.Sprintf("c%d", i), Name: fmt.Sprintf("n%d", i), ImageID: im.ID, State: state})
		}
		for i := 0; i < rng.Intn(5); i++ {
			f.Cache = append(f.Cache, dockeract.CacheRecord{ID: fmt.Sprintf("k%d", i), Size: 5, InUse: rng.Intn(3) == 0, LastUsed: now0.Add(-time.Duration(rng.Intn(400)) * time.Hour)})
		}
		before := append([]dockeract.Image(nil), f.ImageList...)
		static := func() ([]neverEntry, []string) {
			e, _ := tooling("restic-backup", "standby-sqlite", "failback-rsync")()
			return append(e, neverEntry{composeNamed, "named by a compose file"}, neverEntry{pinned, "pinned by a compose file"}), nil
		}
		p := prune(f, pruneSet(), static)
		plan, err := p.Plan(bg)
		if err != nil {
			aborted++
			if !strings.Contains(err.Error(), "never-remove") {
				t.Fatalf("iteration %d: only the never-list may abort a plan: %v", iter, err)
			}
			if len(f.Called("Remove")) != 0 {
				t.Fatalf("iteration %d: an aborted plan removed something", iter)
			}
			continue
		}
		accepted++
		usedID := map[string]bool{}
		for _, c := range f.ContainerList {
			usedID[c.ImageID] = true
		}
		for _, it := range plan.Items {
			if it.Kind != "image" {
				continue
			}
			if isTooling(it.ID) || it.ID == composeNamed || strings.HasSuffix(it.ID, ":latest") {
				t.Fatalf("iteration %d: planned %s", iter, it.ID)
			}
		}
		if _, err := p.Apply(bg, plan); err != nil {
			t.Fatal(err)
		}
		after := map[string]dockeract.Image{}
		for _, im := range f.ImageList {
			after[im.ID] = im
		}
		for _, im := range before {
			now, exists := after[im.ID]
			if usedID[im.ID] && !exists {
				t.Fatalf("iteration %d: removed image %s that a container uses", iter, im.ID)
			}
			if len(im.Digests) > 0 && len(im.Tags) == 0 && !exists && im.Digests[0] == pinned {
				t.Fatalf("iteration %d: removed %s, which a compose file pins by digest", iter, im.ID)
			}
			for _, tag := range im.Tags {
				stays := exists && contains(now.Tags, tag)
				if (isTooling(tag) || tag == composeNamed || strings.HasSuffix(tag, ":latest") || !strings.HasPrefix(tag, ciRepo)) && !stays {
					t.Fatalf("iteration %d: %s was removed from %s", iter, tag, im.ID)
				}
			}
		}
	}
	if aborted == 0 || accepted == 0 {
		t.Errorf("the generator should exercise both outcomes: %d aborted, %d accepted", aborted, accepted)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestPruneThroughTheRunnerRecordsTheAudit(t *testing.T) {
	f := atlasLike()
	g := newRig(t, Entry{prune(f, pruneSet(), tooling("restic-backup")), cfg(manifest.ModeOn)})
	g.r.Entries[0].Cfg.MaxObjects, g.r.Entries[0].Cfg.MaxBytes = 50, 1e9
	run, err := g.r.Run(bg, "prune", RunOptions{})
	if err != nil || run.Status != state.StatusOK || run.Objects != 7 || !run.Applied {
		t.Fatalf("%+v %v", run, err)
	}
	got, _ := g.db.Run(bg, run.ID)
	done := 0
	for _, it := range got.Items {
		if it.Outcome == state.ItemDone {
			done++
		}
	}
	if done != 7 || got.Items[0].Reason == "" {
		t.Errorf("every removal is in the audit trail with its reason: %+v", got.Items)
	}
}

func TestForHostBuildsPruneFromTheManifest(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, "docker", "svc"), 0o755)
	os.WriteFile(filepath.Join(home, "docker", "svc", "docker-compose.yaml"), []byte("services:\n  web:\n    image: git.rootiest.dev/rootiest/hermes-ci:pinned\n"), 0o644)
	m := &manifest.Manifest{
		ToolingImages: []string{"restic-backup"},
		Hosts: map[string]manifest.Host{"a": {Maintenance: &manifest.Maintenance{Prune: &manifest.PruneConfig{
			TaskConfig: manifest.TaskConfig{Mode: "on", Schedule: "sun 04:13"}, CIImageTags: []string{ciRepo + "*-ci"}}}}},
		Services: map[string]manifest.Service{"svc": {Compose: "docker/svc", Home: "a"}},
	}
	f := atlasLike()
	entries, err := ForHost(m, "a", Deps{Docker: f, Home: home, Now: func() time.Time { return now0 }})
	if err != nil || len(entries) != 1 || entries[0].Task.Name() != "prune" || entries[0].Cfg.Mode != manifest.ModeOn {
		t.Fatalf("%v %v", entries, err)
	}
	// The compose file names hermes-ci:pinned, which the CI pattern would otherwise plan (here it is not in the engine, so add it).
	f.ImageList = append(f.ImageList, dockeract.Image{ID: "sha256:pp", Tags: []string{ciRepo + "hermes-ci:pinned"}, Size: 9})
	if _, err := entries[0].Task.Plan(bg); err == nil || !strings.Contains(err.Error(), "hermes-ci:pinned") || !strings.Contains(err.Error(), "docker-compose.yaml") {
		t.Errorf("the compose file's image is on the never-list: %v", err)
	}
}

func TestUntaggedMeansNoTagsAndDigestPinsProtect(t *testing.T) {
	f := &dockeract.Fake{Now: func() time.Time { return now0 }, ImageList: []dockeract.Image{
		{ID: "sha256:d1", Digests: []string{"git.rootiest.dev/rootiest/fish-ci@sha256:aaa"}, Size: 575}, // digest-only, nothing uses it: Docker prunes it
		{ID: "sha256:d2", Digests: []string{"alpine@sha256:bbb"}, Size: 10},                             // digest-only, pinned by a compose file
		{ID: "sha256:d3", Digests: []string{"valkey/valkey@sha256:ccc"}, Size: 114},                     // digest-only, a container uses it
		{ID: "sha256:d4", Size: 5}, // no digest at all
	}, ContainerList: []dockeract.Container{{ID: "c1", Name: "immich_redis", ImageID: "sha256:d3", State: "running"}}}
	static := func() ([]neverEntry, []string) {
		return []neverEntry{{"alpine@sha256:bbb", "named by a compose file"}}, nil
	}
	p := prune(f, PruneSettings{Dangling: true}, static)
	plan, err := p.Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(plan); !reflect.DeepEqual(got, []string{"image sha256:d1", "image sha256:d4"}) {
		t.Errorf("plan: %v", got)
	}
	if !strings.Contains(plan.Items[0].Reason, "only its digest remains") || !strings.Contains(plan.Items[0].Reason, "fish-ci@sha256:aaa") {
		t.Errorf("the reason says why a tagless image still has a digest: %q", plan.Items[0].Reason)
	}
	if !strings.Contains(plan.Note, "1 untagged images kept because a compose file or version_lock pins them by digest") || !strings.Contains(plan.Note, "1 left alone because a container uses them") {
		t.Errorf("note: %q", plan.Note)
	}
	// Apply re-checks the pin too: a compose file edited between plan and apply to pin d1 protects it.
	p.Static = func() ([]neverEntry, []string) {
		return []neverEntry{{"git.rootiest.dev/rootiest/fish-ci@sha256:aaa", "named by a compose file"}}, nil
	}
	out, _ := p.Apply(bg, plan)
	if out[0].State != state.ItemSkipped || !strings.Contains(out[0].Err, "protected now") || out[1].State != state.ItemDone {
		t.Errorf("%+v", out)
	}
}

func TestPruneDoesNotPlanCacheThatNewerCacheBuildsOn(t *testing.T) {
	// The Heracles case: old records that are parents of records still inside the window cannot be pruned, and used to be planned (and skipped) every time.
	old, recent := now0.Add(-300*time.Hour), now0.Add(-1*time.Hour)
	f := &dockeract.Fake{Now: func() time.Time { return now0 }, Cache: []dockeract.CacheRecord{
		{ID: "root", Size: 100, LastUsed: old},
		{ID: "mid", Size: 200, LastUsed: old, Parents: []string{"root"}},
		{ID: "child", Size: 300, LastUsed: recent, Parents: []string{"mid"}},
		{ID: "a", Size: 1, LastUsed: old},
		{ID: "b", Size: 2, LastUsed: old, Parents: []string{"a"}},
		{ID: "busy", Size: 3, LastUsed: old, InUse: true},
		{ID: "under-busy", Size: 4, LastUsed: old, Parents: []string{"busy"}}, // a parent that is in use is not a candidate anyway; its child is removable
	}}
	p := prune(f, PruneSettings{BuildCacheOlderThan: 168 * time.Hour}, nil)
	plan, err := p.Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(plan); !reflect.DeepEqual(got, []string{"build-cache a", "build-cache b", "build-cache under-busy"}) {
		t.Errorf("plan: %v", got)
	}
	if !strings.Contains(plan.Note, "2 old cache records kept because newer ones build on them") {
		t.Errorf("the note says why old records are not planned: %q", plan.Note)
	}
	out, _ := p.Apply(bg, plan)
	for i, o := range out {
		if o.State != state.ItemDone {
			t.Errorf("%s: %+v (the plan and BuildKit now agree)", plan.Items[i].ID, o)
		}
	}
	if len(f.Cache) != 4 {
		t.Errorf("left: %+v", f.Cache)
	}
}
