// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"errors"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/standby"
)

// fake is a standby with images, and a registry that holds the home's: a pull of a digest it knows gives that image.
type fake struct {
	local    map[string]string // ref -> ID
	registry map[string]string // repository@sha256 -> the image ID a pull gives
	pulled   []string
	pullErr  error
}

func (f *fake) syncer(uses []standby.Use, home map[string]HomeImage) *Syncer {
	return &Syncer{Group: "a", Home: "atlas", Self: "heracles",
		Uses: func(context.Context) ([]standby.Use, []standby.Result, error) {
			return uses, []standby.Result{{Service: "kutt", Check: "compose", Status: standby.Fail, Detail: "cannot read"}}, nil
		},
		Local: func(context.Context) (map[string]string, error) {
			out := map[string]string{}
			for k, v := range f.local {
				out[k] = v
			}
			return out, nil
		},
		HomeImages: func(context.Context) (map[string]HomeImage, error) { return home, nil },
		Pull: func(_ context.Context, from string) error {
			if f.pullErr != nil {
				return f.pullErr
			}
			if _, ok := f.registry[from]; !ok {
				return errors.New("manifest unknown")
			}
			f.pulled = append(f.pulled, from)
			return nil
		},
		Tag: func(_ context.Context, from, ref string) error { f.local[ref] = f.registry[from]; return nil },
	}
}

var (
	uses = []standby.Use{
		{Label: "pocket-id", Ref: "ghcr.io/pocket-id/pocket-id:v2"},
		{Label: "gitea", Ref: "gitea/gitea:28"},
		{Label: "memos", Ref: "neosmemo/memos:stable"},
		{Label: "kutt/server", Ref: "kutt-server:latest", Built: true},
		{Label: "hub-support", Ref: "rootiest-hub:latest"},
		{Label: "opengist", Ref: "thomiceli/opengist:latest"},
	}
	home = map[string]HomeImage{
		"ghcr.io/pocket-id/pocket-id:v2": {ID: "sha256:new-pocket", Digests: []string{"ghcr.io/pocket-id/pocket-id@sha256:p2"}},
		"gitea/gitea:28":                 {ID: "sha256:gitea28", Digests: []string{"other/repo@sha256:x", "gitea/gitea@sha256:g"}},
		"neosmemo/memos:stable":          {ID: "sha256:memos", Digests: []string{"neosmemo/memos@sha256:m"}},
		"kutt-server:latest":             {ID: "sha256:kutt-home"},
		"rootiest-hub:latest":            {ID: "sha256:hub-home"}, // loaded, not pulled: no digest
	}
)

func TestThePlanFollowsTheHomeAndChangesNothing(t *testing.T) {
	f := &fake{local: map[string]string{"ghcr.io/pocket-id/pocket-id:v2": "sha256:old-pocket", "neosmemo/memos:stable": "sha256:memos", "kutt-server:latest": "sha256:kutt-here"}}
	p, err := f.syncer(uses, home).Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Item{}
	for _, it := range p.Items {
		got[it.Ref] = it
	}
	want := map[string]string{"ghcr.io/pocket-id/pocket-id:v2": Pull, "gitea/gitea:28": Pull, "neosmemo/memos:stable": Match,
		"kutt-server:latest": Ship, "rootiest-hub:latest": Ship, "thomiceli/opengist:latest": Unknown}
	for ref, a := range want {
		if got[ref].Action != a {
			t.Errorf("%s: %s (%s), want %s", ref, got[ref].Action, got[ref].Detail, a)
		}
	}
	if got["gitea/gitea:28"].From != "gitea/gitea@sha256:g" || got["ghcr.io/pocket-id/pocket-id:v2"].From != "ghcr.io/pocket-id/pocket-id@sha256:p2" {
		t.Errorf("a pull fetches the home's digest of the same repository: %+v", got)
	}
	if !strings.Contains(got["gitea/gitea:28"].Detail, "not here") || !strings.Contains(got["ghcr.io/pocket-id/pocket-id:v2"].Detail, "another image") {
		t.Errorf("details: %+v", got)
	}
	if len(f.pulled) != 0 {
		t.Error("a plan pulls nothing")
	}
	if len(p.Unread) != 1 || p.Count(Pull) != 2 {
		t.Errorf("a service that cannot be read is named: %+v", p)
	}
}

func TestApplyPullsTheHomesDigestsAndChecksThem(t *testing.T) {
	f := &fake{local: map[string]string{"ghcr.io/pocket-id/pocket-id:v2": "sha256:old-pocket", "neosmemo/memos:stable": "sha256:memos"},
		registry: map[string]string{"ghcr.io/pocket-id/pocket-id@sha256:p2": "sha256:new-pocket", "gitea/gitea@sha256:g": "sha256:gitea28"}}
	s := f.syncer(uses, home)
	p, _ := s.Plan(context.Background())
	var recorded []Item
	p, err := s.Apply(context.Background(), p, func(it Item) { recorded = append(recorded, it) })
	if err != nil {
		t.Fatal(err)
	}
	if p.Count(Synced) != 2 || p.Count(Failed) != 0 || len(recorded) != 2 {
		t.Fatalf("both pulled and verified: %+v", p.Items)
	}
	if f.local["ghcr.io/pocket-id/pocket-id:v2"] != "sha256:new-pocket" || f.local["gitea/gitea:28"] != "sha256:gitea28" {
		t.Errorf("the compose references name the home's images now: %v", f.local)
	}
	if !strings.Contains(p.Items[0].Detail, "it was old-pocket") {
		t.Errorf("the detail says what it replaced: %q", p.Items[0].Detail)
	}
	if p.Count(Ship) != 2 || p.Count(Unknown) != 1 {
		t.Error("what is not pulled stays as planned")
	}
}

func TestApplyNamesAPullThatGivesAnotherImage(t *testing.T) {
	f := &fake{local: map[string]string{},
		registry: map[string]string{"ghcr.io/pocket-id/pocket-id@sha256:p2": "sha256:arm64-build"}}
	s := f.syncer(uses[:2], home)
	p, _ := s.Plan(context.Background())
	p, err := s.Apply(context.Background(), p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Items[0].Action != Failed || !strings.Contains(p.Items[0].Detail, "another platform") {
		t.Errorf("an image that is not the home's after the pull fails: %+v", p.Items[0])
	}
	if p.Items[1].Action != Failed || !strings.Contains(p.Items[1].Detail, "manifest unknown") || !strings.Contains(p.Items[1].Detail, "ship it instead") {
		t.Errorf("a pull that fails is named and the rest go on: %+v", p.Items[1])
	}
}

func TestAHomeThatCannotBeAskedIsAnError(t *testing.T) {
	f := &fake{local: map[string]string{}}
	s := f.syncer(uses, home)
	s.HomeImages = func(context.Context) (map[string]HomeImage, error) { return nil, errors.New("connection refused") }
	if _, err := s.Plan(context.Background()); err == nil || !strings.Contains(err.Error(), "atlas") {
		t.Errorf("without the home's images there is no plan: %v", err)
	}
}

func TestDigestForMatchesTheRepository(t *testing.T) {
	for _, c := range []struct{ ref, want string }{
		{"postgres:16", "postgres@sha256:pg"},
		{"gitea/gitea:28", "docker.io/gitea/gitea@sha256:g"},
		{"localhost:5000/app:v1", "localhost:5000/app@sha256:l"},
		{"ghcr.io/x/y:v2", ""},
		{"gitea/gitea:28.2.0@sha256:g", "docker.io/gitea/gitea@sha256:g"},
		{"localhost:5000/app:v1@sha256:l", "localhost:5000/app@sha256:l"},
		{"docker.io/library/postgres:16@sha256:pg", "postgres@sha256:pg"},
	} {
		if got := digestFor(c.ref, []string{"postgres@sha256:pg", "docker.io/gitea/gitea@sha256:g", "localhost:5000/app@sha256:l", "ghcr.io/x/z@sha256:z"}); got != c.want {
			t.Errorf("%s: %q, want %q", c.ref, got, c.want)
		}
	}
}

func TestTagAsDropsTheDigest(t *testing.T) {
	for ref, want := range map[string]string{
		"gitea/gitea:28":                      "gitea/gitea:28",
		"gitea/gitea:28.2.0@sha256:g":         "gitea/gitea:28.2.0",
		"localhost:5000/team/app:v1@sha256:l": "localhost:5000/team/app:v1",
		"gitea/gitea@sha256:g":                "",
		"localhost:5000/app":                  "localhost:5000/app",
	} {
		if got := tagAs(ref); got != want {
			t.Errorf("tagAs(%q) = %q, want %q", ref, got, want)
		}
	}
}

// A standby syncs a compose ref that pins a digest by pulling the home's digest and tagging it as repository:tag: Docker refuses a tag with a
// digest, and lists the image under the pinned ref once it carries the tag (hermes #256).
func TestADigestPinnedRefIsPulledAndTaggedWithoutItsDigest(t *testing.T) {
	const ref = "vaultwarden/server:1.37.4@sha256:efb"
	f := &fake{local: map[string]string{}, registry: map[string]string{"vaultwarden/server@sha256:efb": "sha256:vw"}}
	s := f.syncer([]standby.Use{{Label: "vaultwarden", Ref: ref}},
		map[string]HomeImage{ref: {ID: "sha256:vw", Digests: []string{"vaultwarden/server@sha256:efb"}}})
	var tagged []string
	s.Tag = func(_ context.Context, from, as string) error {
		tagged = append(tagged, as)
		f.local[as] = f.registry[from]
		f.local[as+"@sha256:efb"] = f.registry[from] // as the real Local lists a tagged image under its pinned ref
		return nil
	}
	p, err := s.Plan(context.Background())
	if err != nil || len(p.Items) != 1 || p.Items[0].Action != Pull || p.Items[0].From != "vaultwarden/server@sha256:efb" {
		t.Fatalf("%v %+v", err, p.Items)
	}
	p, err = s.Apply(context.Background(), p, nil)
	if err != nil || p.Items[0].Action != Synced || strings.Join(tagged, ",") != "vaultwarden/server:1.37.4" {
		t.Errorf("%v %+v tagged %v", err, p.Items, tagged)
	}
}
