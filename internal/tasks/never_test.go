// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestSplitRef(t *testing.T) {
	for in, want := range map[string][2]string{
		"restic-backup":        {"restic-backup", ""},
		"restic-backup:latest": {"restic-backup", "latest"},
		"git.rootiest.dev/rootiest/hermes-ci:cb29788": {"git.rootiest.dev/rootiest/hermes-ci", "cb29788"},
		"registry:5000/team/app":                      {"registry:5000/team/app", ""},
		"registry:5000/team/app:1.2":                  {"registry:5000/team/app", "1.2"},
		// A digest is neither (the containerd image store lists an image pulled by digest with this reference among its tags: Heracles, 2026-11-23).
		"gitea/runner@sha256:a19f8dd10e66":       {"gitea/runner", ""},
		"gitea/gitea:28.3.0@sha256:8967bf9deaf3": {"gitea/gitea", "28.3.0"},
		"registry:5000/team/app@sha256:0123":     {"registry:5000/team/app", ""},
	} {
		if repo, tag := SplitRef(in); repo != want[0] || tag != want[1] {
			t.Errorf("SplitRef(%q) = %q, %q; want %q, %q", in, repo, tag, want[0], want[1])
		}
	}
}

func TestNeverProtects(t *testing.T) {
	n := &Never{}
	n.Add("restic-backup", "tooling_images")      // a repository: every tag
	n.Add("standby-sqlite:1.0", "tooling_images") // one tag
	n.Add("failback-*", "tooling_images")         // a wildcard repository
	n.UseContainers([]dockeract.Container{{Name: "web", ImageID: "sha256:used"}})
	for ref, want := range map[string]bool{
		"restic-backup:latest": true, "restic-backup:1": true, "restic-backup": true,
		"standby-sqlite:1.0": true, "standby-sqlite:2.0": false,
		"failback-rsync:x": true, "failback-other:y": true,
		"nginx:1": false, "x/restic-backup:1": false,
	} {
		if _, got := n.Protects("sha256:other", ref); got != want {
			t.Errorf("Protects(%q) = %v, want %v", ref, got, want)
		}
	}
	if why, ok := n.Protects("sha256:used", "nginx:1"); !ok || why == "" {
		t.Errorf("an image a container uses is protected whatever its tag: %q %v", why, ok)
	}
	if c, ok := n.Used("sha256:used"); !ok || c != "web" {
		t.Errorf("Used: %q %v", c, ok)
	}
}

func TestComposeImages(t *testing.T) {
	home := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("docker/web/docker-compose.yaml", "services:\n  web:\n    image: ghcr.io/x/web:1.2\n  db:\n    image: postgres\n  var:\n    image: ${REG}/thing:${TAG}\n  dig:\n    image: alpine@sha256:abc\n  build:\n    build: .\n")
	write("docker/web/docker-compose.override.yaml", "services:\n  web:\n    image: ghcr.io/x/web:override\n")
	write("docker/standby/compose.yml", "services:\n  s:\n    image: standby/img:3\n")
	write("docker/elsewhere/docker-compose.yaml", "services:\n  e:\n    image: not/on-this-host:1\n")
	write("abs/compose.yaml", "services:\n  a:\n    image: abs/img:1\n")
	write("abs/compose.override.yaml", "services:\n  a:\n    image: abs/img:override\n")
	m := &manifest.Manifest{Services: map[string]manifest.Service{
		"web":       {Compose: "docker/web", Home: "a"},
		"standby":   {Compose: "docker/standby", Home: "b", Fallbacks: []string{"a"}, VersionLock: &manifest.Lock{Image: "locked/img"}},
		"elsewhere": {Compose: "docker/elsewhere", Home: "b"},
		"absolute":  {Compose: filepath.Join(home, "abs"), Live: []string{"a", "b"}},
		"moved":     {Compose: "docker/none", Home: "b", ComposeOn: map[string]string{"a": "docker/web"}},
	}}
	entries, unresolved := ComposeImages(home, m, "a")
	var refs []string
	for _, e := range entries {
		refs = append(refs, e.pattern)
	}
	sort.Strings(refs)
	want := []string{
		"abs/img:1", "abs/img:override",
		"alpine@sha256:abc", "alpine@sha256:abc", // a digest pin stays as it is
		"ghcr.io/x/web:1.2", "ghcr.io/x/web:1.2", "ghcr.io/x/web:override", "ghcr.io/x/web:override", // web, and "moved" which uses the same directory here
		"locked/img:latest", "postgres:latest", "postgres:latest",
		"standby/img:3",
	}
	if !reflect.DeepEqual(refs, want) {
		t.Errorf("never-list entries:\n got  %v\n want %v", refs, want)
	}
	if len(unresolved) != 2 || unresolved[0][:7] != "${REG}/" {
		t.Errorf("unresolved: %v", unresolved)
	}
	for _, r := range refs {
		if r == "not/on-this-host:1" {
			t.Error("a service that is not on this host is not protected here")
		}
	}
}

func TestPinnedRefs(t *testing.T) {
	for in, want := range map[string][]string{
		"vaultwarden/server:1.37.4@sha256:abc": {"vaultwarden/server:1.37.4", "vaultwarden/server@sha256:abc"},
		"x/y@sha256:abc":                       {"x/y@sha256:abc"},
		"redis":                                {"redis:latest"},
		"reg:5000/a/b:v2":                      {"reg:5000/a/b:v2"},
	} {
		if got := pinnedRefs(in); !slices.Equal(got, want) {
			t.Errorf("pinnedRefs(%q) = %v, want %v", in, got, want)
		}
	}
	var n Never
	for _, r := range pinnedRefs("vaultwarden/server:1.37.4@sha256:abc") {
		n.Add(r, "test")
	}
	if _, ok := n.Protects("sha256:img", "vaultwarden/server:1.37.4"); !ok {
		t.Error("the pinned tag is not protected")
	}
	if _, ok := n.ProtectsDigests("sha256:img", []string{"vaultwarden/server@sha256:abc"}); !ok {
		t.Error("the pinned digest is not protected")
	}
}
