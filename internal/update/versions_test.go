// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/registry"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
)

// fakeRegistry is a registry's tag lists and what each tag points at, by repository.
type fakeRegistry struct {
	tags    map[string][]string          // repository -> tags
	digests map[string]map[string]string // repository -> tag -> sha256:...
	heads   int
}

func (f *fakeRegistry) Tags(_ context.Context, ref string) ([]string, error) {
	t, ok := f.tags[repoOf(ref)]
	if !ok {
		return nil, errors.New("no such repository")
	}
	return t, nil
}

func (f *fakeRegistry) Digest(_ context.Context, ref, tag string) (string, error) {
	f.heads++
	if d, ok := f.digests[repoOf(ref)][tag]; ok {
		return d, nil
	}
	return "", errors.New("no such tag")
}

func repoOf(ref string) string {
	ref = strings.SplitN(ref, "@", 2)[0]
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}

// versionPlanner plans one service whose compose file names ref, running the image with digest runs, against reg.
func versionPlanner(ref, runs, label string, reg *fakeRegistry, rng string) *HomePlanner {
	return &HomePlanner{Self: "atlas",
		Uses: func(context.Context) ([]standby.Use, []standby.Result, error) {
			return []standby.Use{{Service: "svc", Compose: "svc", Dir: "/h/docker/svc", Ref: ref}}, nil, nil
		},
		Running: func(context.Context, string, string) (Running, error) {
			return Running{Container: "svc", ImageID: "sha256:img", Digests: []string{repoOf(ref) + "@" + runs}, Version: label, Healthy: true, State: "running"}, nil
		},
		Remote: func(_ context.Context, r string) (string, error) {
			_, tag, _ := strings.Cut(r, ":")
			if d, ok := reg.digests[repoOf(r)][tag]; ok {
				return repoOf(r) + "@" + d, nil
			}
			return "", errors.New("no such manifest")
		},
		Locked:     func(string) string { return "" },
		HealthHTTP: func(string) string { return "" },
		Paths:      func(string) []string { return nil },
		Tags:       reg.Tags, TagDigest: reg.Digest,
		Range: func(string, string) string { return rng },
		ImageAt: func(dir, _ string, _ []string) (string, string, error) {
			return dir + "/compose.yaml", ref, nil
		},
	}
}

func planOne(t *testing.T, h *HomePlanner) HomeItem {
	t.Helper()
	p, err := h.Plan(context.Background(), nil)
	if err != nil || len(p.Items) != 1 {
		t.Fatalf("plan: %v %+v", err, p.Items)
	}
	return p.Items[0]
}

func newerOf(it HomeItem) string {
	var out []string
	for _, n := range it.Newer {
		out = append(out, fmt.Sprintf("%s(%s): %s", n.Version, n.Level, n.Why))
	}
	return strings.Join(out, "; ")
}

var mattermost = &fakeRegistry{
	tags: map[string][]string{"mattermost/mattermost-team-edition": {"12.0.2", "12.1.0", "12.1", "12.1.2", "12.1.3-rc1", "12.2.0", "13.0.1", "latest"}},
	digests: map[string]map[string]string{"mattermost/mattermost-team-edition": {
		"12.1.0": "sha256:a", "12.1.2": "sha256:b", "12.2.0": "sha256:c", "13.0.1": "sha256:d"}},
}

const mmRef = "mattermost/mattermost-team-edition:12.1.0@sha256:a"

// A pinned version: the tag list says what is newer, and without a range nothing moves; every newer level is reported with why.
func TestAPinnedVersionWithoutARangeIsReported(t *testing.T) {
	it := planOne(t, versionPlanner(mmRef, "sha256:a", "", mattermost, ""))
	if it.Action != HomeCurrent || it.Current != "12.1.0" || it.Candidate != "" {
		t.Fatalf("%+v", it)
	}
	want := "13.0.1(major): update: is not set (the compose file's tag is kept); 12.2.0(minor): update: is not set (the compose file's tag is kept); 12.1.2(patch): update: is not set (the compose file's tag is kept)"
	if got := newerOf(it); got != want {
		t.Errorf("newer:\n got %s\nwant %s", got, want)
	}
}

// With a range, the newest version inside it is the candidate; a release candidate never is. The compose file's tag (and its digest pin) moves to
// it, and what is beyond the range is reported.
func TestAPinnedVersionMovesInsideItsRange(t *testing.T) {
	h := versionPlanner(mmRef, "sha256:a", "", mattermost, "patch")
	h.MoveTags = true
	it := planOne(t, h)
	if it.Action != HomeUpdate || it.Candidate != "12.1.2" || !it.InRange || it.To != "mattermost/mattermost-team-edition:12.1.2@sha256:b" ||
		it.From != "mattermost/mattermost-team-edition@sha256:b" || it.Health != "docker" {
		t.Fatalf("%+v", it)
	}
	if got := newerOf(it); got != "13.0.1(major): a major: outside update: patch; 12.2.0(minor): a minor: outside update: patch" {
		t.Errorf("newer: %s", got)
	}
	h = versionPlanner(mmRef, "sha256:a", "", mattermost, "minor")
	h.MoveTags = true
	if it := planOne(t, h); it.Candidate != "12.2.0" || it.To != "mattermost/mattermost-team-edition:12.2.0@sha256:c" {
		t.Errorf("minor: %+v", it)
	}
	// without a digest pin, the new tag has none either
	h = versionPlanner("mattermost/mattermost-team-edition:12.1.0", "sha256:a", "", mattermost, "patch")
	h.MoveTags = true
	if it := planOne(t, h); it.To != "mattermost/mattermost-team-edition:12.1.2" {
		t.Errorf("no pin: %+v", it)
	}
}

// A pinned service that can move gets the checks every update has (the first dry run: ntfy showed CURRENT, not PAIRED, and the runners CURRENT,
// not NOHEALTH, because a pinned image returned before them).
func TestAMovingPinnedServiceIsChecked(t *testing.T) {
	h := versionPlanner(mmRef, "sha256:a", "", mattermost, "patch")
	h.MoveTags = true
	h.Live = func(string) []string { return []string{"heracles"} }
	h.Shares = func(string) bool { return true }
	if it := planOne(t, h); it.Action != HomePaired || it.Candidate != "12.1.2" {
		t.Errorf("paired: %+v", it)
	}
	h = versionPlanner(mmRef, "sha256:a", "", mattermost, "patch")
	h.MoveTags = true
	h.Running = func(context.Context, string, string) (Running, error) {
		return Running{Container: "svc", ImageID: "sha256:img", Digests: []string{"mattermost/mattermost-team-edition@sha256:a"}, State: "running"}, nil
	}
	it := planOne(t, h)
	if it.Action != HomeNoHealth {
		t.Errorf("no health check: %+v", it)
	}
	if !strings.Contains(newerOf(it), "12.1.2(patch): in range, not taken: it has no Docker healthcheck") {
		t.Errorf("the candidate not taken says why: %s", newerOf(it))
	}
}

// A failover group's home moves its tag as a service outside the groups does (its backups follow, cmd/hermes); a planner that does not move tags
// reports the candidate in range with the reason. A move a backup cannot follow is held: NOFOLLOW, with the candidate among the newer versions.
func TestAGroupsServiceMovesItsTag(t *testing.T) {
	h := versionPlanner(mmRef, "sha256:a", "", mattermost, "patch")
	h.Group = "a"
	it := planOne(t, h)
	if it.Action != HomeCurrent || it.Candidate != "12.1.2" || it.To != "" || !strings.Contains(newerOf(it), "12.1.2(patch): in range, not taken: this plan does not move compose files") {
		t.Fatalf("without MoveTags: %+v %s", it, newerOf(it))
	}
	h.MoveTags = true
	it = planOne(t, h)
	if it.Action != HomeUpdate || it.To == "" {
		t.Fatalf("with MoveTags: %+v", it)
	}
	it.HoldMove("heracles cannot follow the move: it names another image")
	if it.Action != HomeNoFollow || it.To != "" || it.File != "" || !strings.Contains(it.Detail, "heracles cannot follow") {
		t.Errorf("held: %+v", it)
	}
	if got := newerOf(it); !strings.HasPrefix(got, "12.1.2(patch): in range, not taken: heracles cannot follow the move") {
		t.Errorf("held newer: %s", got)
	}
}

var mongo = &fakeRegistry{
	tags: map[string][]string{"mongo": {"8.0.20", "8.0", "8", "9.0.1", "9.0", "9", "latest", "8.0.20-noble", "9.1.0-rc0", "24.04x"}},
	digests: map[string]map[string]string{"mongo": {
		"8.0.20": "sha256:m8", "8.0": "sha256:m8", "8": "sha256:m8", "9.0.1": "sha256:m9", "9.0": "sha256:m9", "9": "sha256:m9", "latest": "sha256:m9",
		"nightly": "sha256:nn"}},
}

// A moving tag that jumped a major is reported, not applied: the versions come from the tag list (mongo's label says 24.04, its Ubuntu base).
func TestLatestThatJumpedAMajorIsReported(t *testing.T) {
	it := planOne(t, versionPlanner("mongo:latest", "sha256:m8", "24.04", mongo, ""))
	if it.Action != HomeOutside || it.Current != "8.0.20" || it.Candidate != "9.0.1" || it.InRange {
		t.Fatalf("%+v", it)
	}
	if !strings.Contains(it.Detail, "a major from 8.0.20") {
		t.Errorf("detail: %s", it.Detail)
	}
}

// A moving tag that moved inside its family is applied as before, and newer versions outside the tag are reported.
func TestAMovingTagInsideItsRangeIsApplied(t *testing.T) {
	reg := &fakeRegistry{
		tags: map[string][]string{"ghcr.io/immich-app/immich-server": {"v3", "v3.4.1", "v3.4.2", "v4.0.0", "v3.5.0-rc1", "commit-abc", "pr-12"}},
		digests: map[string]map[string]string{"ghcr.io/immich-app/immich-server": {
			"v3": "sha256:i2", "v3.4.1": "sha256:i1", "v3.4.2": "sha256:i2", "v4.0.0": "sha256:i4"}},
	}
	it := planOne(t, versionPlanner("ghcr.io/immich-app/immich-server:v3", "sha256:i1", "v3.4.1", reg, ""))
	if it.Action != HomeUpdate || it.Current != "v3.4.1" || it.Candidate != "v3.4.2" || !it.InRange || it.To != "" {
		t.Fatalf("%+v", it)
	}
	if got := newerOf(it); got != "v4.0.0(major): outside the tag v3 the compose file names" {
		t.Errorf("newer: %s", got)
	}
}

// A moving tag that points at an image no release names (a nightly) is not applied; nor when the running version cannot be told at all.
func TestAMovingTagOnANightlyIsNotApplied(t *testing.T) {
	reg := &fakeRegistry{tags: mongo.tags, digests: map[string]map[string]string{"mongo": {"8.0.20": "sha256:m8", "latest": "sha256:nn"}}}
	it := planOne(t, versionPlanner("mongo:latest", "sha256:m8", "", reg, ""))
	if it.Action != HomeUnknown || !strings.Contains(it.Detail, "no release tag names") {
		t.Errorf("nightly: %+v", it)
	}
	// the running image is no release either, and its label is not a version of the family: not applied
	reg = &fakeRegistry{tags: mongo.tags, digests: mongo.digests}
	it = planOne(t, versionPlanner("mongo:latest", "sha256:old", "24.04", reg, ""))
	if it.Action != HomeUnknown || !strings.Contains(it.Detail, "the version that runs cannot be told") {
		t.Errorf("unknown current: %+v", it)
	}
	// a label that is a version of the family is the fallback
	it = planOne(t, versionPlanner("mongo:latest", "sha256:old", "8.0.19", reg, ""))
	if it.Current != "8.0.19" || it.Action != HomeOutside {
		t.Errorf("label fallback: %+v", it)
	}
}

// update: none: what an update could take is reported, never applied.
func TestUpdateNoneIsNeverApplied(t *testing.T) {
	reg := &fakeRegistry{tags: mongo.tags, digests: map[string]map[string]string{"mongo": {"8.0.20": "sha256:new"}}}
	it := planOne(t, versionPlanner("mongo:8.0.20", "sha256:m8", "", reg, "none"))
	if it.Action != HomeManual || !strings.Contains(newerOf(it), "9.0.1(major): update: none (updated by hand)") {
		t.Errorf("%+v %s", it, newerOf(it))
	}
}

// A version_lock holds the version: what is newer is reported as held by it.
func TestALockedServiceReportsNewerAsHeld(t *testing.T) {
	h := versionPlanner(mmRef, "sha256:a", "", mattermost, "")
	h.Locked = func(string) string { return "mattermost/mattermost-team-edition:12.1.0@sha256:a" }
	it := planOne(t, h)
	if it.Action != HomeCurrent || !strings.Contains(newerOf(it), "12.1.2(patch): version_lock pins mattermost/mattermost-team-edition:12.1.0@sha256:a") {
		t.Errorf("%+v %s", it, newerOf(it))
	}
}

// A tag list that cannot be read leaves the plan as it was, with a note; a host that cannot ask the registry is UNKNOWN, not "built here".
func TestRegistryFailuresAreSaid(t *testing.T) {
	reg := &fakeRegistry{tags: map[string][]string{}, digests: mattermost.digests}
	it := planOne(t, versionPlanner(mmRef, "sha256:a", "", reg, "patch"))
	if it.Action != HomeCurrent || !strings.Contains(it.Note, "no such repository") {
		t.Errorf("%+v", it)
	}
	h := versionPlanner("eclipse-mosquitto:2.0.22", "sha256:a", "", reg, "")
	h.Remote = func(context.Context, string) (string, error) {
		return "", fmt.Errorf("%w: unknown flag: --format", ErrCannotAsk)
	}
	if it := planOne(t, h); it.Action != HomeUnknown || !strings.Contains(it.Detail, "cannot ask the registry") {
		t.Errorf("old Docker: %+v", it)
	}
}

// A tag list too long to read (immich's machine-learning image, 200,000 tags): a moving tag that is a version itself keeps its major, so an
// unset or minor range takes the new image with a note; latest cannot be judged.
func TestATagListTooLongToRead(t *testing.T) {
	tooMany := func(context.Context, string) ([]string, error) {
		return nil, fmt.Errorf("x: %w: not all were read", registry.ErrTooMany)
	}
	reg := &fakeRegistry{digests: map[string]map[string]string{"ghcr.io/immich-app/immich-machine-learning": {"v3": "sha256:new"}, "mongo": {"latest": "sha256:new"}}}
	h := versionPlanner("ghcr.io/immich-app/immich-machine-learning:v3", "sha256:old", "v3.4.1", reg, "")
	h.Tags = tooMany
	if it := planOne(t, h); it.Action != HomeUpdate || !strings.Contains(it.Note, "the tag v3 keeps the image inside the same major") {
		t.Errorf("v3: %+v", it)
	}
	h = versionPlanner("mongo:latest", "sha256:old", "", reg, "")
	h.Tags = tooMany
	if it := planOne(t, h); it.Action != HomeUnknown {
		t.Errorf("latest: %+v", it)
	}
}

// A moving tag pinned to a digest (valkey:9@sha256:...) with a range: the pin moves on the same tag when the version it points at now is inside
// the range; unset, the pin is the owner's and stays.
func TestAPinnedMovingTagRefreshesItsPin(t *testing.T) {
	reg := &fakeRegistry{
		tags: map[string][]string{"docker.io/valkey/valkey": {"9", "9.0", "9.0.1", "9.0.2", "10.0.0"}},
		digests: map[string]map[string]string{"docker.io/valkey/valkey": {
			"9": "sha256:v2", "9.0": "sha256:v2", "9.0.1": "sha256:v1", "9.0.2": "sha256:v2", "10.0.0": "sha256:v10"}},
	}
	h := versionPlanner("docker.io/valkey/valkey:9@sha256:v1", "sha256:v1", "", reg, "minor")
	h.MoveTags = true
	it := planOne(t, h)
	if it.Action != HomeUpdate || it.Current != "9.0.1" || it.Candidate != "9.0.2" || it.To != "docker.io/valkey/valkey:9@sha256:v2" || it.From != "docker.io/valkey/valkey@sha256:v2" {
		t.Fatalf("%+v", it)
	}
	if got := newerOf(it); got != "10.0.0(major): outside the tag 9 the compose file names" {
		t.Errorf("newer: %s", got)
	}
	h = versionPlanner("docker.io/valkey/valkey:9@sha256:v1", "sha256:v1", "", reg, "")
	h.MoveTags = true
	it = planOne(t, h)
	if it.Action != HomeCurrent || it.To != "" {
		t.Errorf("unset: %+v", it)
	}
	// with no range the pin is the owner's choice: a newer release inside the tag is not "in range"
	if got := newerOf(it); !strings.Contains(got, "9.0.2(patch): update: is not set (the compose file's digest pin is kept)") {
		t.Errorf("unset newer: %s", got)
	}
}

// A service with standby copies elsewhere keeps its tag: their compose files would still name the old one.
func TestAServiceWithStandbyCopiesDoesNotMoveItsTag(t *testing.T) {
	h := versionPlanner(mmRef, "sha256:a", "", mattermost, "patch")
	h.MoveTags = true
	h.Copies = func(string) []string { return []string{"heracles"} }
	it := planOne(t, h)
	if it.Action != HomeCurrent || it.To != "" || !strings.Contains(newerOf(it), "12.1.2(patch): in range, not taken: its standby copies on heracles") {
		t.Errorf("%+v %s", it, newerOf(it))
	}
}

// An image pinned by its digest alone names no tag to follow: its pin stays.
func TestADigestWithoutATagIsNotRefreshed(t *testing.T) {
	reg := &fakeRegistry{tags: map[string][]string{"docker.io/valkey/valkey": {"latest", "9.0.1", "9.0.2"}},
		digests: map[string]map[string]string{"docker.io/valkey/valkey": {"latest": "sha256:v2", "9.0.1": "sha256:v1", "9.0.2": "sha256:v2"}}}
	h := versionPlanner("docker.io/valkey/valkey@sha256:v1", "sha256:v1", "", reg, "minor")
	h.MoveTags = true
	if it := planOne(t, h); it.Action != HomeCurrent || it.To != "" {
		t.Errorf("%+v", it)
	}
}

// A range per compose service: the app keeps to patch releases while its Postgres takes its minor ones (fixes only), each item planned by its own.
func TestEachComposeServiceTakesItsOwnRange(t *testing.T) {
	pg := &fakeRegistry{
		tags:    map[string][]string{"postgres": {"16.16-alpine", "16.17-alpine", "17.1-alpine"}},
		digests: map[string]map[string]string{"postgres": {"16.16-alpine": "sha256:p16", "16.17-alpine": "sha256:p1617", "17.1-alpine": "sha256:p17"}},
	}
	reg := &fakeRegistry{tags: map[string][]string{}, digests: map[string]map[string]string{}}
	for _, r := range []*fakeRegistry{mattermost, pg} {
		for k, v := range r.tags {
			reg.tags[k] = v
		}
		for k, v := range r.digests {
			reg.digests[k] = v
		}
	}
	h := versionPlanner(mmRef, "sha256:a", "", reg, "")
	h.MoveTags = true
	const pgRef = "postgres:16.16-alpine@sha256:p16"
	h.Uses = func(context.Context) ([]standby.Use, []standby.Result, error) {
		return []standby.Use{{Service: "mattermost", Compose: "mattermost", Dir: "/h/docker/mattermost", Ref: mmRef},
			{Service: "mattermost", Compose: "postgres", Dir: "/h/docker/mattermost", Ref: pgRef}}, nil, nil
	}
	h.Running = func(_ context.Context, _, compose string) (Running, error) {
		ref, d := mmRef, "sha256:a"
		if compose == "postgres" {
			ref, d = pgRef, "sha256:p16"
		}
		return Running{Container: compose, ImageID: "sha256:" + compose, Digests: []string{repoOf(ref) + "@" + d}, Healthy: true, State: "running"}, nil
	}
	h.ImageAt = func(_, compose string, _ []string) (string, string, error) {
		if compose == "postgres" {
			return "/h/docker/mattermost/compose.yaml", pgRef, nil
		}
		return "/h/docker/mattermost/compose.yaml", mmRef, nil
	}
	h.Range = func(s, compose string) string {
		return map[string]string{"postgres": "minor"}[compose] + map[bool]string{true: "patch"}[compose == "mattermost"]
	}
	p, err := h.Plan(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 {
		t.Fatalf("items: %+v", p.Items)
	}
	app, db := p.Items[0], p.Items[1]
	if app.Range != "patch" || app.Candidate != "12.1.2" {
		t.Errorf("the app takes patch: %+v", app)
	}
	if db.Range != "minor" || db.Candidate != "16.17-alpine" || db.To != "postgres:16.17-alpine@sha256:p1617" {
		t.Errorf("its Postgres takes its minor release, never the major: %+v", db)
	}
}
