// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func dig(repo string) []string { return []string{repo + "@sha256:0123"} }

// atlasImages is an engine shaped like Atlas on 2026-11-23, when its disk passed 90% (hermes #296): old releases beside what runs, pulled images of
// repositories nothing runs any more, CI images, helpers a script starts with docker run, and the :hermes-prev rollback tags of hermes update.
func atlasImages() *dockeract.Fake {
	return &dockeract.Fake{
		Now: func() time.Time { return now0 },
		ImageList: []dockeract.Image{
			// What runs, and its old releases (the superseded kind's).
			{ID: "sha256:h9", Tags: []string{"rootiest-hub:latest"}, Created: daysAgo(1), Size: 61},
			{ID: "sha256:h2", Tags: []string{"rootiest-hub:pre-location-tip"}, Created: daysAgo(15), Size: 60},
			{ID: "sha256:h1", Tags: []string{"rootiest-hub:pre-guest-api"}, Created: daysAgo(16), Size: 60},
			{ID: "sha256:j1", Tags: []string{"joplin/server:3.7.4"}, Digests: dig("joplin/server"), Created: daysAgo(10), Size: 950},
			{ID: "sha256:j0", Tags: []string{"joplin/server:3.7.3", "joplin/server:latest"}, Digests: dig("joplin/server"), Created: daysAgo(28), Size: 946},
			{ID: "sha256:jp", Tags: []string{"joplin/server:hermes-prev"}, Digests: dig("joplin/server"), Created: daysAgo(40), Size: 949},
			{ID: "sha256:g3", Tags: []string{"gitea/gitea:28.3.0"}, Digests: dig("gitea/gitea"), Created: daysAgo(14), Size: 262},
			{ID: "sha256:g2", Tags: []string{"gitea/gitea:28", "gitea/gitea:28.2.0"}, Digests: dig("gitea/gitea"), Created: daysAgo(35), Size: 261},
			// Pulled, of repositories nothing here runs: the orphaned kind's.
			{ID: "sha256:o1", Tags: []string{"ghcr.io/homeassistant-ai/ha-mcp:latest"}, Digests: dig("ghcr.io/homeassistant-ai/ha-mcp"), Created: daysAgo(150), Size: 344},
			{ID: "sha256:o2", Tags: []string{"gitea/act_runner:nightly"}, Digests: dig("gitea/act_runner"), Created: daysAgo(180), Size: 68},
			{ID: "sha256:o3", Tags: []string{"python:3-alpine", "python:3.14-alpine"}, Digests: dig("python"), Created: daysAgo(14), Size: 81},
			{ID: "sha256:o4", Tags: []string{"busybox:1.37"}, Digests: dig("busybox"), Created: daysAgo(700), Size: 6},
			{ID: "sha256:o5", Tags: []string{"alpine:3.20"}, Digests: dig("alpine"), Created: daysAgo(210), Size: 12},
			{ID: "sha256:o6", Tags: []string{"caddy:latest"}, Digests: dig("caddy"), Created: daysAgo(3), Size: 88}, // too young
			{ID: "sha256:o7", Tags: []string{"nginx:1.29"}, Digests: dig("nginx"), Created: time.Time{}, Size: 90},  // build time unknown
			// Never named.
			{ID: "sha256:r0", Tags: []string{"restic-backup:latest"}, Created: daysAgo(11), Size: 70},                                 // built here, and tooling
			{ID: "sha256:r1", Tags: []string{"restic/restic:0.19.1"}, Digests: dig("restic/restic"), Created: daysAgo(120), Size: 66}, // tooling (its base)
			{ID: "sha256:k0", Tags: []string{"kutt-server:latest"}, Created: daysAgo(21), Size: 501},                                  // built here, never pushed
			{ID: "sha256:a3", Tags: []string{"alpine:3", "alpine:latest"}, Digests: dig("alpine"), Created: daysAgo(60), Size: 13},    // tooling (alpine:3)
			{ID: "sha256:m0", Tags: []string{"eclipse-mosquitto:2.0"}, Digests: dig("eclipse-mosquitto"), Created: daysAgo(60), Size: 24},
			{ID: "sha256:vp", Tags: []string{"vaultwarden/server:hermes-prev"}, Digests: dig("vaultwarden/server"), Created: daysAgo(42), Size: 402},
			{ID: "sha256:ci", Tags: []string{ciRepo + "rootiest-hub-ci:latest"}, Digests: dig(ciRepo + "rootiest-hub-ci"), Created: daysAgo(20), Size: 2100},
			{ID: "sha256:ru", Tags: []string{"docker.gitea.com/runner-images:ubuntu-latest"}, Digests: dig("docker.gitea.com/runner-images"), Created: daysAgo(30), Size: 2420},
			{ID: "sha256:pg", Tags: []string{"postgres:16.15"}, Digests: dig("postgres"), Created: daysAgo(21), Size: 642}, // a compose file names it
			{ID: "sha256:x0", Tags: []string{"other/kutt:old", "kutt/kutt:v3.2.6"}, Digests: dig("kutt/kutt"), Created: daysAgo(120), Size: 491},
			{ID: "sha256:u0", Digests: dig("binwiederhier/ntfy"), Created: daysAgo(60), Size: 123}, // untagged: the dangling kind's
		},
		ContainerList: []dockeract.Container{
			{ID: "1", Name: "hub-status", Image: "rootiest-hub:latest", ImageID: "sha256:h9", State: "running"},
			{ID: "2", Name: "joplin-app", Image: "joplin/server:3.7.4", ImageID: "sha256:j1", State: "running"},
			{ID: "3", Name: "gitea", Image: "gitea/gitea:28.3.0@sha256:abc", ImageID: "sha256:g3", State: "created"},
			{ID: "4", Name: "kutt", Image: "kutt/kutt:v3.2.7", ImageID: "sha256:gone", State: "running"}, // its image is not listed: its repository still counts
		},
	}
}

func atlasStatic() ([]neverEntry, []string) {
	return []neverEntry{
		{"restic-backup", "tooling_images"}, {"alpine:3", "tooling_images"}, {"eclipse-mosquitto:2.0", "tooling_images"},
		{"restic/restic", "tooling_images"}, {"docker.gitea.com/runner-images", "tooling_images"},
		{RollbackTag, "the rollback tag hermes update keeps"},
		{"postgres:16.15", "named by a compose file"},
	}, nil
}

func atlasSet() PruneSettings {
	return PruneSettings{
		CIImageTags:         []string{ciRepo + "*-ci"},
		SupersededOlderThan: 14 * 24 * time.Hour, SupersededKeep: 1,
		OrphanedOlderThan: 7 * 24 * time.Hour,
	}
}

func TestOrphanedPlansPulledImagesOfRepositoriesNothingRuns(t *testing.T) {
	plan, err := prune(atlasImages(), atlasSet(), atlasStatic).Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	var orphaned, superseded []string
	for _, it := range plan.Items {
		switch {
		case strings.HasPrefix(it.Reason, "orphaned: "):
			orphaned = append(orphaned, it.ID)
		case strings.HasPrefix(it.Reason, "superseded: "):
			superseded = append(superseded, it.ID)
		}
	}
	want := []string{
		"alpine:3.20",
		"busybox:1.37",
		"ghcr.io/homeassistant-ai/ha-mcp:latest",
		"gitea/act_runner:nightly",
		"python:3-alpine", // both tags of the one image
		"python:3.14-alpine",
	}
	if !reflect.DeepEqual(orphaned, want) {
		t.Errorf("orphaned:\n got %v\nwant %v", orphaned, want)
	}
	// The superseded kind keeps its share: old releases of what runs, the newest of each kept as a rollback point (gitea 28.2.0, joplin 3.7.3,
	// hub pre-location-tip), and joplin's :hermes-prev is protected besides.
	wantSup := []string{"rootiest-hub:pre-guest-api"}
	if !reflect.DeepEqual(superseded, wantSup) {
		t.Errorf("superseded:\n got %v\nwant %v", superseded, wantSup)
	}
	for _, it := range plan.Items {
		for _, never := range []string{"restic-backup:", "restic/restic:", "kutt-server:", "kutt/kutt:", "other/kutt:", "alpine:3", "alpine:latest",
			"eclipse-mosquitto:", ":hermes-prev", "rootiest-hub-ci:", "runner-images:", "postgres:", "caddy:", "nginx:", "rootiest-hub:latest", "joplin/server:3.7.4"} {
			if strings.Contains(it.ID, never) && it.ID != "alpine:3.20" {
				t.Errorf("planned %s (%s)", it.ID, it.Reason)
			}
		}
	}
	if !strings.Contains(plan.Note, "6 orphaned tags") {
		t.Errorf("note: %q", plan.Note)
	}
	// What the plan frees, in all and per kind: an image's size once, on its last tag.
	if !strings.Contains(plan.Note, "; frees ") || !strings.Contains(plan.Note, "orphaned 511 B") || !strings.Contains(plan.Note, "superseded 60 B") {
		t.Errorf("note does not say what it frees per kind: %q", plan.Note)
	}
}

func TestOrphanedIsOffUnlessSet(t *testing.T) {
	set := atlasSet()
	set.OrphanedOlderThan = 0
	plan, err := prune(atlasImages(), set, atlasStatic).Plan(bg)
	if err != nil || strings.Contains(plan.Note, "orphaned") {
		t.Fatalf("%q %v", plan.Note, err)
	}
	for _, it := range plan.Items {
		if strings.HasPrefix(it.Reason, "orphaned: ") {
			t.Errorf("planned while off: %+v", it)
		}
	}
}

// An image pulled by digest alone, which the containerd image store lists with its digest reference as a tag, has the repository before the "@":
// a container running another image of that repository keeps it out of the orphaned plan, and the reason names the repository.
func TestOrphanedReadsTheRepositoryOfADigestReference(t *testing.T) {
	f := atlasImages()
	f.ImageList = append(f.ImageList, dockeract.Image{ID: "sha256:d0", Tags: []string{"joplin/server@sha256:d0d0"}, Digests: []string{"joplin/server@sha256:d0d0"},
		Created: daysAgo(90), Size: 5}, dockeract.Image{ID: "sha256:d1", Tags: []string{"gitea/runner@sha256:a19f"}, Digests: []string{"gitea/runner@sha256:a19f"},
		Created: daysAgo(30), Size: 63})
	plan, err := prune(f, atlasSet(), atlasStatic).Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range plan.Items {
		if strings.Contains(it.ID, "@sha256:") {
			got = append(got, it.ID+" | "+it.Reason)
		}
	}
	// joplin/server runs here: superseded's to judge, and with joplin 3.7.3 the newer candidate it is not the rollback point it would be alone.
	want := []string{
		"gitea/runner@sha256:a19f | orphaned: no container here runs gitea/runner; pulled, built 2026-09-16, more than 168h0m0s ago",
		"joplin/server@sha256:d0d0 | superseded: joplin-app runs a newer joplin/server image; this one was built 2026-07-18, more than 336h0m0s ago",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
}

// A repository added to tooling_images leaves the orphaned plan at the next plan, without a restart: Static is called at every plan.
func TestOrphanedHonoursToolingImagesAddedLater(t *testing.T) {
	tooling := []neverEntry{}
	static := func() ([]neverEntry, []string) { e, _ := atlasStatic(); return append(e, tooling...), nil }
	p := prune(atlasImages(), atlasSet(), static)
	plan, err := p.Plan(bg)
	if err != nil || !reflect.DeepEqual(orphanedIDs(plan)[:1], []string{"alpine:3.20"}) {
		t.Fatalf("%v %v", orphanedIDs(plan), err)
	}
	tooling = append(tooling, neverEntry{"alpine:3.20", "tooling_images"}, neverEntry{"python", "tooling_images"})
	plan, err = p.Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := orphanedIDs(plan), []string{"busybox:1.37", "ghcr.io/homeassistant-ai/ha-mcp:latest", "gitea/act_runner:nightly"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after the tooling_images entries:\n got %v\nwant %v", got, want)
	}
}

// An image with one tag protected (a :hermes-prev beside a plain tag) is left alone whole, as the superseded kind does: no partial untag.
func TestOrphanedLeavesAnImageWithAProtectedTag(t *testing.T) {
	f := atlasImages()
	f.ImageList = append(f.ImageList, dockeract.Image{ID: "sha256:w0", Tags: []string{"wakapi/old:1", "wakapi/old:hermes-prev"}, Digests: dig("wakapi/old"),
		Created: daysAgo(90), Size: 50})
	plan, err := prune(f, atlasSet(), atlasStatic).Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range orphanedIDs(plan) {
		if strings.HasPrefix(id, "wakapi/old") {
			t.Errorf("planned %s", id)
		}
	}
}

// The second guard still stands behind the kind: the rule never names a protected tag, and RollbackTag protects that tag of every repository, and
// only that tag.
func TestRollbackTagProtectsThatTagOfEveryRepository(t *testing.T) {
	n := &Never{}
	n.Add(RollbackTag, "rollback")
	for ref, want := range map[string]bool{
		"ghcr.io/pocket-id/pocket-id:hermes-prev": true,
		"vaultwarden/server:hermes-prev":          true,
		"registry:5000/x/y:hermes-prev":           true,
		"vaultwarden/server:latest":               false,
		"hermes-prev":                             false, // a repository named so, :latest
		"sha256:abc":                              false,
	} {
		if _, got := n.Protects("sha256:none", ref); got != want {
			t.Errorf("%s: %v, want %v", ref, got, want)
		}
	}
	if _, got := n.ProtectsDigests("sha256:none", []string{"x/y@sha256:0123"}); got {
		t.Error("a tag entry must not protect a digest")
	}
}

func TestOrphanedOlderThanFromTheManifest(t *testing.T) {
	s, err := PruneSettingsFrom(manifest.PruneConfig{OrphanedOlderThan: "336h"})
	if err != nil || s.OrphanedOlderThan != 336*time.Hour {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := PruneSettingsFrom(manifest.PruneConfig{OrphanedOlderThan: "two weeks"}); err == nil {
		t.Error("a bad duration must fail")
	}
}

func orphanedIDs(p Plan) []string {
	var out []string
	for _, it := range p.Items {
		if strings.HasPrefix(it.Reason, "orphaned: ") {
			out = append(out, it.ID)
		}
	}
	return out
}

// TestPropertyOrphanedNeverRemovesWhatItMustNot generates engines and checks every plan with both image kinds on: the orphaned kind never names an
// image a container uses, an image built here (no digest), a repository a container runs, a CI repository, a protected tag, an image inside the age,
// and it never trips the second guard.
func TestPropertyOrphanedNeverRemovesWhatItMustNot(t *testing.T) {
	rng := rand.New(rand.NewSource(20261123))
	repos := []string{"app", "db", "helper", "tool", ciRepo + "x-ci", "gone"}
	planned := 0
	for iter := 0; iter < 400; iter++ {
		f := &dockeract.Fake{Now: func() time.Time { return now0 }}
		for i := 0; i < 2+rng.Intn(10); i++ {
			repo := repos[rng.Intn(len(repos))]
			im := dockeract.Image{ID: fmt.Sprintf("sha256:%02d", i), Created: daysAgo(rng.Intn(60)), Size: 1}
			if rng.Intn(3) > 0 {
				im.Digests = dig(repo)
			}
			for j := 0; j < 1+rng.Intn(2); j++ {
				tag := fmt.Sprintf("%d-%d", i, j)
				if rng.Intn(6) == 0 {
					tag = "hermes-prev"
				}
				im.Tags = append(im.Tags, repo+":"+tag)
			}
			f.ImageList = append(f.ImageList, im)
		}
		for i := 0; i < rng.Intn(4); i++ {
			im := f.ImageList[rng.Intn(len(f.ImageList))]
			f.ContainerList = append(f.ContainerList, dockeract.Container{ID: fmt.Sprint(i), Name: fmt.Sprint("c", i), ImageID: im.ID, State: "exited"})
		}
		static := func() ([]neverEntry, []string) {
			return []neverEntry{{"tool", "tooling_images"}, {RollbackTag, "rollback"}}, nil
		}
		set := PruneSettings{CIImageTags: []string{ciRepo + "*-ci"}, SupersededOlderThan: 14 * 24 * time.Hour, SupersededKeep: rng.Intn(3),
			OrphanedOlderThan: 7 * 24 * time.Hour}
		plan, err := prune(f, set, static).Plan(bg)
		if err != nil {
			t.Fatalf("iteration %d: the orphaned rule must never trip the second guard: %v", iter, err)
		}
		used, run := map[string]bool{}, map[string]bool{}
		byID := map[string]dockeract.Image{}
		for _, im := range f.ImageList {
			byID[im.ID] = im
		}
		for _, c := range f.ContainerList {
			used[c.ImageID] = true
			for _, tg := range byID[c.ImageID].Tags {
				r, _ := SplitRef(tg)
				run[r] = true
			}
		}
		cutoff := now0.Add(-set.OrphanedOlderThan)
		for _, it := range plan.Items {
			if !strings.HasPrefix(it.Reason, "orphaned: ") {
				continue
			}
			planned++
			id, _ := imageOf(it.ID, f.ImageList)
			im := byID[id]
			for _, tg := range im.Tags {
				r, tag := SplitRef(tg)
				switch {
				case used[id], len(im.Digests) == 0, run[r], r == "tool", tag == "hermes-prev", strings.HasSuffix(r, "-ci"), !im.Created.Before(cutoff):
					t.Fatalf("iteration %d: planned %s (image %+v)", iter, it.ID, im)
				}
			}
		}
	}
	if planned == 0 {
		t.Error("the generator should plan something")
	}
}
