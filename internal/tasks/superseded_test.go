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

func daysAgo(n int) time.Time { return now0.Add(-time.Duration(n) * 24 * time.Hour) }

// heraclesImages is an engine shaped like Heracles on 2026-11-22, when the disk guard first warned: old releases of what the standby containers run
// beside them, rollback tags of local builds, and helper images that no container runs.
func heraclesImages() *dockeract.Fake {
	return &dockeract.Fake{
		Now: func() time.Time { return now0 },
		ImageList: []dockeract.Image{
			{ID: "sha256:c1", Tags: []string{"couchdb:3.5.3"}, Created: daysAgo(21), Size: 474},
			{ID: "sha256:c0", Tags: []string{"couchdb:3.5.2.1"}, Created: daysAgo(42), Size: 464},
			{ID: "sha256:v2", Tags: []string{"vaultwarden/server:1.37.5"}, Created: daysAgo(14), Size: 416},
			{ID: "sha256:v1", Tags: []string{"vaultwarden/server:1.37.4", "vaultwarden/server:latest"}, Created: daysAgo(42), Size: 402},
			{ID: "sha256:v0", Tags: []string{"vaultwarden/server:1.37.3"}, Created: daysAgo(70), Size: 400},
			{ID: "sha256:h9", Tags: []string{"rootiest-hub:latest"}, Created: daysAgo(1), Size: 61},
			{ID: "sha256:h3", Tags: []string{"rootiest-hub:pre-animated-logo"}, Created: daysAgo(3), Size: 60},   // too young to go
			{ID: "sha256:h2", Tags: []string{"rootiest-hub:pre-location-tip"}, Created: daysAgo(15), Size: 60},   // the rollback point
			{ID: "sha256:h1", Tags: []string{"rootiest-hub:pre-guest-api"}, Created: daysAgo(16), Size: 60},      // goes
			{ID: "sha256:h0", Tags: []string{"rootiest-hub:pre-app-sign-in"}, Created: daysAgo(22), Size: 60},    // goes
			{ID: "sha256:r0", Tags: []string{"restic-backup:latest"}, Created: daysAgo(60), Size: 70},            // tooling, no container
			{ID: "sha256:m0", Tags: []string{"eclipse-mosquitto:2.0"}, Created: daysAgo(60), Size: 24},           // no container runs mosquitto
			{ID: "sha256:g4", Tags: []string{"gitea/gitea:28.4.0"}, Created: daysAgo(10), Size: 263},             // newer than what runs
			{ID: "sha256:g3", Tags: []string{"gitea/gitea:28.3.0"}, Created: daysAgo(14), Size: 262},
			{ID: "sha256:g2", Tags: []string{"gitea/gitea:28.2.0"}, Created: daysAgo(28), Size: 261},             // a compose file names it
			{ID: "sha256:x0", Tags: []string{"kutt-server:old", "other/kutt:old"}, Created: daysAgo(60), Size: 9}, // two repositories
			{ID: "sha256:n1", Digests: []string{"binwiederhier/ntfy@sha256:n1"}, Created: daysAgo(10), Size: 124}, // runs, lost its tag
			{ID: "sha256:n0", Tags: []string{"binwiederhier/ntfy:v2.29.0"}, Created: daysAgo(42), Size: 123},
			{ID: "sha256:k1", Tags: []string{"kutt-server:v3.2.6"}, Created: daysAgo(14), Size: 491},
			{ID: "sha256:z0", Tags: []string{"nginx:1.29"}, Created: time.Time{}, Size: 90}, // build time unknown
			{ID: "sha256:z1", Tags: []string{"nginx:1.30"}, Created: daysAgo(28), Size: 93},
		},
		ContainerList: []dockeract.Container{
			{ID: "1", Name: "livesync", Image: "couchdb:3.5.3", ImageID: "sha256:c1", State: "running"},
			{ID: "2", Name: "vaultwarden", Image: "vaultwarden/server:1.37.5", ImageID: "sha256:v2", State: "created"},
			{ID: "3", Name: "hub-status", Image: "rootiest-hub:latest", ImageID: "sha256:h9", State: "running"},
			{ID: "4", Name: "gitea", Image: "gitea/gitea:28.3.0@sha256:abc", ImageID: "sha256:g3", State: "created"},
			{ID: "5", Name: "ntfy", Image: "binwiederhier/ntfy:v2.37.2@sha256:n1", ImageID: "sha256:n1", State: "running"},
			{ID: "6", Name: "kutt", Image: "kutt-server:v3.2.6", ImageID: "sha256:k1", State: "created"},
			{ID: "7", Name: "drill", Image: "nginx:1.30", ImageID: "sha256:z1", State: "created"},
		},
	}
}

func heraclesStatic() ([]neverEntry, []string) {
	return []neverEntry{{"restic-backup", "tooling_images"}, {"gitea/gitea:28.2.0", "named by a compose file"}}, nil
}

func supersededSet(keep int) PruneSettings {
	return PruneSettings{SupersededOlderThan: 14 * 24 * time.Hour, SupersededKeep: keep}
}

func TestSupersededPlansOldReleasesOfWhatRunsAndKeepsARollback(t *testing.T) {
	f := heraclesImages()
	plan, err := prune(f, supersededSet(1), heraclesStatic).Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"image rootiest-hub:pre-app-sign-in", // the two older hub tags; pre-location-tip is the rollback, pre-animated-logo too young
		"image rootiest-hub:pre-guest-api",
		"image vaultwarden/server:1.37.3", // 1.37.4 (with its :latest) is the rollback point
	}
	if got := ids(plan); !reflect.DeepEqual(got, want) {
		t.Errorf("keep 1:\n got %v\nwant %v", got, want)
	}
	if !strings.Contains(plan.Note, "3 superseded tags") || !strings.Contains(plan.Note, "kept as rollback points") {
		t.Errorf("note: %q", plan.Note)
	}
	for _, it := range plan.Items {
		if !strings.HasPrefix(it.Reason, "superseded: ") || it.Bytes == 0 {
			t.Errorf("%+v", it)
		}
	}

	plan, err = prune(f, supersededSet(0), heraclesStatic).Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	want = []string{
		"image binwiederhier/ntfy:v2.29.0", // the running ntfy image lost its tag: its repository comes from how the container was started
		"image couchdb:3.5.2.1",
		"image rootiest-hub:pre-app-sign-in",
		"image rootiest-hub:pre-guest-api",
		"image rootiest-hub:pre-location-tip",
		"image vaultwarden/server:1.37.3",
		"image vaultwarden/server:1.37.4", // both tags of the one image, its size on the last
		"image vaultwarden/server:latest",
	}
	if got := ids(plan); !reflect.DeepEqual(got, want) {
		t.Errorf("keep 0:\n got %v\nwant %v", got, want)
	}
	var vw []int64
	for _, it := range plan.Items {
		if strings.HasPrefix(it.ID, "vaultwarden/server:1.37.4") || it.ID == "vaultwarden/server:latest" {
			vw = append(vw, it.Bytes)
		}
	}
	if !reflect.DeepEqual(vw, []int64{0, 402}) {
		t.Errorf("an image's size is counted once: %v", vw)
	}
	// Never named, at any keep: helpers no container runs, a newer image than what runs, a compose-named tag, a two-repository image, an unknown build time.
	for _, it := range plan.Items {
		for _, never := range []string{"restic-backup", "eclipse-mosquitto", "gitea/gitea", "kutt-server", "other/kutt", "nginx"} {
			if strings.HasPrefix(it.ID, never+":") {
				t.Errorf("planned %s", it.ID)
			}
		}
	}

	if _, err := prune(f, supersededSet(0), heraclesStatic).Apply(bg, plan); err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, im := range f.ImageList {
		left[im.ID] = true
	}
	for _, id := range []string{"sha256:n0", "sha256:c0", "sha256:h0", "sha256:h1", "sha256:h2", "sha256:v0", "sha256:v1"} {
		if left[id] {
			t.Errorf("%s should be gone", id)
		}
	}
	for _, id := range []string{"sha256:c1", "sha256:v2", "sha256:h9", "sha256:h3", "sha256:r0", "sha256:m0", "sha256:g4", "sha256:g3", "sha256:g2", "sha256:x0", "sha256:n1"} {
		if !left[id] {
			t.Errorf("%s should stay", id)
		}
	}
}

func TestSupersededIsOffUnlessSet(t *testing.T) {
	plan, err := prune(heraclesImages(), PruneSettings{SupersededKeep: 0}, heraclesStatic).Plan(bg)
	if err != nil || len(plan.Items) != 0 || strings.Contains(plan.Note, "superseded") {
		t.Errorf("off: %v %q %v", ids(plan), plan.Note, err)
	}
	s, err := PruneSettingsFrom(manifest.PruneConfig{})
	if err != nil || s.SupersededOlderThan != 0 || s.SupersededKeep != 1 {
		t.Errorf("defaults: %+v %v", s, err)
	}
	zero := 0
	s, err = PruneSettingsFrom(manifest.PruneConfig{SupersededOlderThan: "336h", SupersededKeep: &zero})
	if err != nil || s.SupersededOlderThan != 336*time.Hour || s.SupersededKeep != 0 {
		t.Errorf("set: %+v %v", s, err)
	}
}

func TestSupersededDoesNotPlanWhatACIRuleAlreadyPlanned(t *testing.T) {
	f := &dockeract.Fake{
		Now: func() time.Time { return now0 },
		ImageList: []dockeract.Image{
			{ID: "sha256:b", Tags: []string{ciRepo + "x-ci:new"}, Created: daysAgo(30), Size: 2},
			{ID: "sha256:a", Tags: []string{ciRepo + "x-ci:old"}, Created: daysAgo(60), Size: 1},
		},
		ContainerList: []dockeract.Container{{ID: "1", Name: "job", ImageID: "sha256:b", State: "running"}},
	}
	set := supersededSet(0)
	set.CIImageTags = []string{ciRepo + "*-ci"}
	plan, err := prune(f, set, nil).Plan(bg)
	if err != nil || !reflect.DeepEqual(ids(plan), []string{"image " + ciRepo + "x-ci:old"}) || !strings.Contains(plan.Note, "1 CI tags") || !strings.Contains(plan.Note, "0 superseded") {
		t.Errorf("%v %q %v", ids(plan), plan.Note, err)
	}
}

// TestPropertySupersededNeverRemovesWhatItMustNot generates engines and checks every plan: no image a container uses, no protected tag, no
// repository no container runs, nothing built after what runs or inside the age, and the keep newest candidates of each repository always stay.
func TestPropertySupersededNeverRemovesWhatItMustNot(t *testing.T) {
	rng := rand.New(rand.NewSource(20261122))
	repos := []string{"app", "db", "helper", "tool"}
	planned := 0
	for iter := 0; iter < 400; iter++ {
		f := &dockeract.Fake{Now: func() time.Time { return now0 }}
		for i := 0; i < 2+rng.Intn(10); i++ {
			repo := repos[rng.Intn(len(repos))]
			im := dockeract.Image{ID: fmt.Sprintf("sha256:%02d", i), Created: daysAgo(rng.Intn(60)), Size: 1}
			for j := 0; j < 1+rng.Intn(2); j++ {
				im.Tags = append(im.Tags, fmt.Sprintf("%s:%d-%d", repo, i, j))
			}
			f.ImageList = append(f.ImageList, im)
		}
		for i := 0; i < rng.Intn(4); i++ {
			im := f.ImageList[rng.Intn(len(f.ImageList))]
			if strings.HasPrefix(im.Tags[0], "helper:") {
				continue // no container ever runs a helper
			}
			f.ContainerList = append(f.ContainerList, dockeract.Container{ID: fmt.Sprint(i), Name: fmt.Sprint("c", i), ImageID: im.ID, State: "exited"})
		}
		static := func() ([]neverEntry, []string) { return []neverEntry{{"tool", "tooling_images"}}, nil }
		keep := rng.Intn(3)
		set := supersededSet(keep)
		plan, err := prune(f, set, static).Plan(bg)
		if err != nil {
			t.Fatalf("iteration %d: the superseded rule must never trip the second guard: %v", iter, err)
		}
		used, newest := map[string]bool{}, map[string]time.Time{}
		byID := map[string]dockeract.Image{}
		for _, im := range f.ImageList {
			byID[im.ID] = im
		}
		for _, c := range f.ContainerList {
			used[c.ImageID] = true
			im := byID[c.ImageID]
			r, _ := SplitRef(im.Tags[0])
			if im.Created.After(newest[r]) {
				newest[r] = im.Created
			}
		}
		cutoff := now0.Add(-set.SupersededOlderThan)
		gone := map[string]bool{}
		for _, it := range plan.Items {
			planned++
			id, _ := imageOf(it.ID, f.ImageList)
			im := byID[id]
			r, _ := SplitRef(it.ID)
			switch {
			case used[id]:
				t.Fatalf("iteration %d: planned %s, which a container uses", iter, it.ID)
			case r == "tool" || r == "helper":
				t.Fatalf("iteration %d: planned %s", iter, it.ID)
			case newest[r].IsZero() || !im.Created.Before(newest[r]) || !im.Created.Before(cutoff):
				t.Fatalf("iteration %d: planned %s, not superseded and old", iter, it.ID)
			}
			gone[id] = true
		}
		// The keep newest candidates of each repository stay.
		for r, n := range newest {
			if r == "tool" {
				continue // protected: never planned, whatever keep says
			}
			var cands []dockeract.Image
			for _, im := range f.ImageList {
				if rr, _ := SplitRef(im.Tags[0]); rr == r && !used[im.ID] && im.Created.Before(n) && im.Created.Before(cutoff) {
					cands = append(cands, im)
				}
			}
			kept := 0
			for _, im := range cands {
				if !gone[im.ID] {
					kept++
				}
			}
			if want := min(keep, len(cands)); kept != want {
				t.Fatalf("iteration %d: repository %s keeps %d of %d candidates, want %d", iter, r, kept, len(cands), want)
			}
		}
	}
	if planned == 0 {
		t.Error("the generator should plan something")
	}
}
