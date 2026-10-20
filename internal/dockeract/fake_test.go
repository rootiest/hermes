// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package dockeract

import (
	"errors"
	"testing"
	"time"
)

func TestFakeRefusesWhatDockerRefuses(t *testing.T) {
	f := &Fake{
		ImageList: []Image{
			{ID: "sha256:a", Tags: []string{"x/ci:1", "x/ci:latest"}},
			{ID: "sha256:b", Tags: []string{"used:1"}},
			{ID: "sha256:c"},
			{ID: "sha256:d", Tags: []string{"gone:1"}},
		},
		ContainerList: []Container{
			{ID: "c1", Name: "web", ImageID: "sha256:b", State: "running", Volumes: []string{"data"}},
			{ID: "c2", Name: "old", ImageID: "sha256:d", State: "exited"},
		},
		VolumeList: []Volume{{Name: "data"}, {Name: "free"}},
	}
	// An image ID with several tags is refused without force.
	if err := f.RemoveImage(bg, "sha256:a"); !errors.Is(err, ErrInUse) {
		t.Errorf("an ID with several tags: %v", err)
	}
	// Untagging one of two tags is fine; the image survives with the other.
	if err := f.RemoveImage(bg, "x/ci:1"); err != nil || len(f.ImageList[0].Tags) != 1 {
		t.Errorf("untag: %v %+v", err, f.ImageList[0])
	}
	// The last tag of an image a container uses is refused.
	if err := f.RemoveImage(bg, "used:1"); !errors.Is(err, ErrInUse) {
		t.Errorf("used image: %v", err)
	}
	// A dangling image goes by ID; an unknown one is not found.
	if err := f.RemoveImage(bg, "sha256:c"); err != nil {
		t.Errorf("dangling: %v", err)
	}
	if err := f.RemoveImage(bg, "sha256:zzz"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	// Volumes: mounted is refused, free goes.
	if err := f.RemoveVolume(bg, "data"); !errors.Is(err, ErrInUse) {
		t.Errorf("mounted volume: %v", err)
	}
	if err := f.RemoveVolume(bg, "free"); err != nil {
		t.Errorf("free volume: %v", err)
	}
	// Containers: running is refused, stopped goes.
	if err := f.RemoveContainer(bg, "c1"); !errors.Is(err, ErrInUse) {
		t.Errorf("running container: %v", err)
	}
	if err := f.RemoveContainer(bg, "c2"); err != nil {
		t.Errorf("stopped container: %v", err)
	}
	// Now the image that container used is no longer used, so its last tag can go.
	if err := f.RemoveImage(bg, "gone:1"); err != nil {
		t.Errorf("an image whose container was removed: %v", err)
	}
	if n := len(f.Called("RemoveImage")); n != 6 {
		t.Errorf("calls are logged: %d", n)
	}
}

func TestFakePruneBuildCache(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	f := &Fake{Now: func() time.Time { return now }, Cache: []CacheRecord{
		{ID: "old", Size: 10, LastUsed: now.Add(-200 * time.Hour)},
		{ID: "never", Size: 5},
		{ID: "recent", Size: 7, LastUsed: now.Add(-1 * time.Hour)},
		{ID: "busy", Size: 9, InUse: true, LastUsed: now.Add(-500 * time.Hour)},
	}}
	p, err := f.PruneBuildCache(bg, 168*time.Hour)
	if err != nil || len(p.Deleted) != 2 || p.Freed != 15 || len(f.Cache) != 2 {
		t.Errorf("%+v %v %+v", p, err, f.Cache)
	}
}

func TestFakePruneKeepsRecordsThatKeptRecordsBuildOn(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	old, recent := now.Add(-300*time.Hour), now.Add(-1*time.Hour)
	f := &Fake{Now: func() time.Time { return now }, Cache: []CacheRecord{
		{ID: "root", Size: 1, LastUsed: old},                           // old, but "kept-child" builds on it
		{ID: "mid", Size: 2, LastUsed: old, Parents: []string{"root"}}, // old, and a kept record builds on it
		{ID: "kept-child", Size: 3, LastUsed: recent, Parents: []string{"mid"}},
		{ID: "a", Size: 4, LastUsed: old}, // a whole old chain: all of it goes
		{ID: "b", Size: 5, LastUsed: old, Parents: []string{"a"}},
		{ID: "c", Size: 6, LastUsed: old, Parents: []string{"b"}},
	}}
	p, err := f.PruneBuildCache(bg, 168*time.Hour)
	if err != nil || len(p.Deleted) != 3 || p.Freed != 15 {
		t.Fatalf("%+v %v", p, err)
	}
	if len(f.Cache) != 3 {
		t.Errorf("root, mid and kept-child stay: %+v", f.Cache)
	}
}

func TestFakeFailureInjection(t *testing.T) {
	f := &Fake{Fail: map[string]error{"RemoveVolume v": errors.New("disk on fire")}, VolumeList: []Volume{{Name: "v"}}}
	if err := f.RemoveVolume(bg, "v"); err == nil || err.Error() != "disk on fire" || len(f.VolumeList) != 1 {
		t.Errorf("%v", err)
	}
}

func TestFakeStopStartAndRoot(t *testing.T) {
	f := &Fake{ContainerList: []Container{{ID: "c1", Name: "runner", State: "running"}}}
	if err := f.StopContainer(bg, "runner", time.Second); err != nil || f.ContainerList[0].State != "exited" {
		t.Errorf("stop: %v %+v", err, f.ContainerList[0])
	}
	if err := f.StartContainer(bg, "c1"); err != nil || f.ContainerList[0].State != "running" {
		t.Errorf("start: %v %+v", err, f.ContainerList[0])
	}
	if err := f.StopContainer(bg, "nope", time.Second); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	if r, _ := f.RootDir(bg); r != "/var/lib/docker" {
		t.Errorf("default root: %q", r)
	}
	f.Root = "/data/docker"
	if r, _ := f.RootDir(bg); r != "/data/docker" {
		t.Errorf("root: %q", r)
	}
}

func TestFakePauseFollowsTheEnginesStates(t *testing.T) {
	f := &Fake{ContainerList: []Container{{ID: "a", Name: "portainer", State: "running"}, {ID: "b", Name: "stopped", State: "exited"}}}
	if err := f.PauseContainer(bg, "portainer"); err != nil || f.ContainerList[0].State != "paused" {
		t.Fatalf("%v %v", err, f.ContainerList)
	}
	if f.PauseContainer(bg, "portainer") == nil {
		t.Error("a paused container cannot be paused")
	}
	if err := f.UnpauseContainer(bg, "portainer"); err != nil || f.ContainerList[0].State != "running" {
		t.Fatalf("%v", err)
	}
	if f.UnpauseContainer(bg, "portainer") == nil || f.PauseContainer(bg, "stopped") == nil || !errors.Is(f.PauseContainer(bg, "zz"), ErrNotFound) {
		t.Error("only a running container is paused, only a paused one thawed, an unknown one is not found")
	}
	f.Fail = map[string]error{"PauseContainer portainer": errors.New("boom")}
	if f.PauseContainer(bg, "portainer") == nil {
		t.Error("a forced failure")
	}
}
