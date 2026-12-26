// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package standby

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// The output of `docker compose config --format json` on Heracles on 2026-10-22, trimmed to what matters.
const kuttJSON = `{"name":"kutt","networks":{"caddy_net":{"name":"caddy_net","ipam":{},"external":true}},
 "services":{"server":{"container_name":"kutt","networks":{"caddy_net":null},"build":{"context":"/home/rootiest/docker/kutt","dockerfile":"Dockerfile"}}}}`
const giteaJSON = `{"name":"gitea","networks":{"caddy_net":{"name":"caddy_net","ipam":{},"external":true},"hooks_net":{"name":"hooks_net","ipam":{},"external":true}},
 "services":{"gitea":{"image":"gitea/gitea:28","networks":{"caddy_net":null,"hooks_net":null}}}}`

func TestTheRealComposeOutputIsUnderstood(t *testing.T) {
	k, err := ParseComposeJSON([]byte(kuttJSON))
	if err != nil {
		t.Fatal(err)
	}
	s := k.Services["server"]
	if k.Project != "kutt" || s.Image != "" || s.Build == nil || s.Build.Context != "/home/rootiest/docker/kutt" || s.Build.Dockerfile != "Dockerfile" ||
		!k.Networks["caddy_net"].External || len(s.Networks) != 1 {
		t.Errorf("a built service, a project name and an external network: %+v", k)
	}
	g, _ := ParseComposeJSON([]byte(giteaJSON))
	if gs := g.Services["gitea"]; gs.Image != "gitea/gitea:28" || len(gs.Networks) != 2 || !g.Networks["hooks_net"].External {
		t.Errorf("%+v", g)
	}
	old, _ := ParseComposeJSON([]byte(`{"networks":{"n":{"external":{"name":"real"}},"p":{}},"services":{}}`))
	if !old.Networks["n"].External || old.Networks["p"].External {
		t.Errorf("an older Compose says external with an object: %+v", old.Networks)
	}
	if _, err := ParseComposeJSON([]byte("not json")); err == nil {
		t.Error("garbage is an error")
	}
}

const fleet = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles:
    tailnet: 100.64.0.2
    role: witness
    promoted_marker: docker/standby/PROMOTED
    maintenance:
      prune: {mode: on, schedule: "daily 04:41", ci_image_tags: ["git.rootiest.dev/rootiest/*-ci", "ghcr.io/pocket-id/*"]}
      disk-guard: {mode: on, schedule: "every 1m", low: 6GiB, stop: [kutt]}
failover_groups:
  a: {home: atlas, backups: [heracles]}
services:
  gitea:
    compose: docker/gitea
    home: atlas
    fallbacks: [heracles]
    failover: a
    data: [{path: docker/gitea/data/gitea.db, kind: sqlite}]
    replica: {mode: on, install: true, schedule: "every 30m"}
  kutt: {compose: docker/kutt, home: atlas, fallbacks: [heracles], failover: a}
  pocket-id:
    compose: docker/pocket-id
    home: atlas
    fallbacks: [heracles]
    failover: a
    data: [{path: docker/pocket-id/data/pocket-id.db, kind: sqlite}]
    replica: {mode: on, install: true, schedule: "every 5m"}
`

type fakeDocker struct {
	images []dockeract.Image
	nets   []dockeract.Network
	root   string
}

func (f fakeDocker) Images(context.Context) ([]dockeract.Image, error)     { return f.images, nil }
func (f fakeDocker) Networks(context.Context) ([]dockeract.Network, error) { return f.nets, nil }
func (f fakeDocker) RootDir(context.Context) (string, error)               { return f.root, nil }

type fakeInfo struct{ dir bool }

func (fakeInfo) Name() string       { return "" }
func (fakeInfo) Size() int64        { return 0 }
func (fakeInfo) Mode() fs.FileMode  { return 0 }
func (fakeInfo) ModTime() time.Time { return time.Time{} }
func (i fakeInfo) IsDir() bool      { return i.dir }
func (fakeInfo) Sys() any           { return nil }

// readyHost is Heracles as it should be: every directory, network and image there.
func readyHost(t *testing.T) *Checker {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(fleet))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	files := map[string]bool{ // path -> is a directory
		"/h/docker/gitea": true, "/h/docker/kutt": true, "/h/docker/pocket-id": true, "/h/docker/kutt/Dockerfile": false,
	}
	compose := map[string]string{
		"/h/docker/gitea": giteaJSON,
		"/h/docker/kutt":  strings.ReplaceAll(kuttJSON, "/home/rootiest/docker/kutt", "/h/docker/kutt"),
		"/h/docker/pocket-id": `{"name":"pocket-id","networks":{"caddy_net":{"name":"caddy_net","external":true}},
			"services":{"pocket-id":{"image":"ghcr.io/pocket-id/pocket-id:v2","networks":{"caddy_net":null}}}}`,
	}
	return &Checker{M: m, Group: "a", Self: "heracles", Home: "/h", Now: func() time.Time { return now },
		Docker: fakeDocker{root: "/var/lib/docker",
			images: []dockeract.Image{{ID: "sha256:gitea1", Tags: []string{"gitea/gitea:28"}}, {ID: "sha256:kutt1", Tags: []string{"kutt-server:latest"}},
				{ID: "sha256:pid1", Tags: []string{"ghcr.io/pocket-id/pocket-id:v2"}}},
			nets: []dockeract.Network{{Name: "caddy_net"}, {Name: "hooks_net"}, {Name: "bridge"}}},
		Compose: func(_ context.Context, dir string) (Compose, error) {
			j, ok := compose[dir]
			if !ok {
				return Compose{}, errors.New("no such project")
			}
			return ParseComposeJSON([]byte(j))
		},
		Stat: func(p string) (fs.FileInfo, error) {
			d, ok := files[p]
			if !ok {
				return nil, os.ErrNotExist
			}
			return fakeInfo{d}, nil
		},
		FreeBytes: func(string) (uint64, error) { return 40 << 30, nil },
		Refreshed: func(context.Context, string, string) (time.Time, time.Duration, bool, error) {
			return now.Add(-3 * time.Minute), 5 * time.Minute, true, nil
		},
		Crontab: func() (string, error) { return "*/5 * * * * caddy-sync\n# 0 4 * * * docker image prune -af\n", nil }}
}

func find(r Report, service, check string) *Result {
	for i := range r.Results {
		if r.Results[i].Service == service && r.Results[i].Check == check {
			return &r.Results[i]
		}
	}
	return nil
}

// findIn is the result of that service and check whose detail mentions what.
func findIn(r Report, service, check, what string) *Result {
	for i := range r.Results {
		x := &r.Results[i]
		if x.Service == service && x.Check == check && strings.Contains(x.Detail, what) {
			return x
		}
	}
	return nil
}

func TestAReadyStandbyHasNothingToReport(t *testing.T) {
	c := readyHost(t)
	// the prune patterns would hit pocket-id's image in this fleet: that is the prune test's business, not this one's
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = []string{"git.rootiest.dev/rootiest/*-ci"}
	rep, err := c.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Ready() || len(rep.Warnings()) != 0 {
		t.Fatalf("nothing failed or warned: %s", rep.Summary())
	}
	for _, want := range [][2]string{{"gitea", "network"}, {"gitea", "image"}, {"kutt/server", "build"}, {"pocket-id", "image"}, {"gitea", "data"}, {"", "disk"}, {"", "prune"}} {
		if r := find(rep, want[0], want[1]); r == nil || r.Status != OK {
			t.Errorf("%v: %+v", want, r)
		}
	}
}

func TestTheThreeThingsGroupAsFirstDrillFoundAreFound(t *testing.T) {
	c := readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	d := c.Docker.(fakeDocker)
	d.nets = []dockeract.Network{{Name: "caddy_net"}}                                                   // no hooks_net
	d.images = []dockeract.Image{{ID: "sha256:pid1", Tags: []string{"ghcr.io/pocket-id/pocket-id:v2"}}} // no gitea, no kutt image
	c.Docker = d
	stat := c.Stat
	c.Stat = func(p string) (fs.FileInfo, error) {
		if p == "/h/docker/kutt/Dockerfile" {
			return nil, os.ErrNotExist // Heracles's kutt directory has no Dockerfile
		}
		return stat(p)
	}
	rep, _ := c.Run(context.Background())
	if rep.Ready() {
		t.Fatalf("not ready:\n%s", rep.Summary())
	}
	if r := findIn(rep, "gitea", "network", "hooks_net"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "declared as external") {
		t.Errorf("hooks_net: %+v", r)
	}
	if r := find(rep, "kutt/server", "build"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "kutt-server:latest") || !strings.Contains(r.Detail, "no Dockerfile") {
		t.Errorf("kutt, built from source, neither the image nor a context: %+v", r)
	}
	if r := find(rep, "gitea", "image"); r == nil || r.Status != Warn || !strings.Contains(r.Detail, "pull") {
		t.Errorf("gitea's image would be pulled during the promotion: %+v", r)
	}
	if got := rep.Problems(); len(got) != 2 {
		t.Errorf("two failures, one warning: %v", got)
	}
}

func TestABuiltServiceWhoseContextIsThereOnlyWarns(t *testing.T) {
	c := readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	d := c.Docker.(fakeDocker)
	d.images = []dockeract.Image{{ID: "x", Tags: []string{"gitea/gitea:28"}}, {ID: "y", Tags: []string{"ghcr.io/pocket-id/pocket-id:v2"}}}
	c.Docker = d
	rep, _ := c.Run(context.Background())
	if r := find(rep, "kutt/server", "build"); r == nil || r.Status != Warn || !strings.Contains(r.Detail, "would build") || !rep.Ready() {
		t.Errorf("a promotion could build it, slowly: %+v", r)
	}
}

func TestAComposeProblemAndAMissingDirectoryAreFailures(t *testing.T) {
	c := readyHost(t)
	c.Compose = func(_ context.Context, dir string) (Compose, error) {
		if strings.HasSuffix(dir, "pocket-id") {
			return Compose{}, errors.New("exit status 1:\n env file /h/docker/pocket-id/.env not found")
		}
		return ParseComposeJSON([]byte(giteaJSON))
	}
	stat := c.Stat
	c.Stat = func(p string) (fs.FileInfo, error) {
		if p == "/h/docker/kutt" {
			return nil, os.ErrNotExist
		}
		return stat(p)
	}
	rep, _ := c.Run(context.Background())
	if r := find(rep, "pocket-id", "compose"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "env file") || strings.Contains(r.Detail, "\n") {
		t.Errorf("compose's own complaint, on one line: %+v", r)
	}
	if r := find(rep, "kutt", "compose"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "is not on heracles") {
		t.Errorf("a missing directory: %+v", r)
	}
}

func TestVersionSkewAgainstTheHomeIsAWarning(t *testing.T) {
	c := readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	c.HomeImages = func(context.Context) (map[string]string, error) {
		return map[string]string{"gitea/gitea:28": "sha256:gitea1", "ghcr.io/pocket-id/pocket-id:v2": "sha256:pidOLD", "kutt-server:latest": "sha256:kutt1"}, nil
	}
	rep, _ := c.Run(context.Background())
	if r := find(rep, "pocket-id", "skew"); r == nil || r.Status != Warn || !strings.Contains(r.Detail, "migrate the data forward") {
		t.Errorf("pocket-id differs: %+v", r)
	}
	if find(rep, "gitea", "skew") != nil || find(rep, "kutt/server", "skew") != nil {
		t.Error("the same image says nothing")
	}
	if !rep.Ready() {
		t.Error("skew is a judgement call, not a refusal")
	}
	c.HomeImages = func(context.Context) (map[string]string, error) { return nil, errors.New("the home does not answer") }
	rep, _ = c.Run(context.Background())
	if r := find(rep, "", HomeUnasked); r == nil || r.Status != Warn || !strings.Contains(r.Detail, "not judged") {
		t.Errorf("an unreachable home is said, not guessed: %+v", r)
	}
	for _, r := range rep.Results {
		if r.Check == "skew" {
			t.Errorf("an unreachable home is not skew: %+v", r)
		}
	}
}

func TestAStaleOrUnrecordedStandbyCopyFails(t *testing.T) {
	c := readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	now := c.now()
	c.Refreshed = func(_ context.Context, s, _ string) (time.Time, time.Duration, bool, error) {
		switch s {
		case "gitea":
			return now.Add(-3 * time.Hour), 30 * time.Minute, true, nil // a 30 minute schedule allows 95 minutes
		case "pocket-id":
			return time.Time{}, 5 * time.Minute, false, nil
		}
		return now, 0, true, nil
	}
	rep, _ := c.Run(context.Background())
	if r := find(rep, "gitea", "data"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "3h0m0s ago") {
		t.Errorf("gitea: %+v", r)
	}
	if r := find(rep, "pocket-id", "data"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "no record") {
		t.Errorf("pocket-id: %+v", r)
	}
	// within its own allowance a copy is fine
	c.Refreshed = func(context.Context, string, string) (time.Time, time.Duration, bool, error) {
		return now.Add(-80 * time.Minute), 30 * time.Minute, true, nil
	}
	rep, _ = c.Run(context.Background())
	if r := find(rep, "gitea", "data"); r == nil || r.Status != OK {
		t.Errorf("80 minutes on a 30 minute schedule: %+v", r)
	}
}

func TestLowDiskFailsAtTheDiskGuardsMark(t *testing.T) {
	c := readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	c.FreeBytes = func(string) (uint64, error) { return 5 << 30, nil } // under the 6GiB the guard stops the runners at
	rep, _ := c.Run(context.Background())
	if r := find(rep, "", "disk"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "6.0 GiB") {
		t.Errorf("%+v", r)
	}
	c.M.Hosts["heracles"].Maintenance.DiskGuard = nil
	c.FreeBytes = func(string) (uint64, error) { return 4 << 30, nil }
	rep, _ = c.Run(context.Background())
	if r := find(rep, "", "disk"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "5.0 GiB") {
		t.Errorf("with no guard the default mark is 5 GiB: %+v", r)
	}
}

func TestAnythingThatWouldPruneTheStandbyImagesFails(t *testing.T) {
	c := readyHost(t) // the fleet's prune task lists ghcr.io/pocket-id/*
	rep, _ := c.Run(context.Background())
	if r := find(rep, "pocket-id", "prune"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "ci_image_tags") {
		t.Errorf("a ci_image_tags pattern that matches a standby image: %+v", r)
	}
	c = readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	c.Crontab = func() (string, error) { return "0 4 * * * /usr/bin/docker image prune -af\n", nil }
	rep, _ = c.Run(context.Background())
	if r := find(rep, "", "prune"); r == nil || r.Status != Fail || !strings.Contains(r.Detail, "every unused image") {
		t.Errorf("a cron prune -a: %+v", r)
	}
	c.Crontab = func() (string, error) {
		return "0 4 * * * docker builder prune -f\n# 0 4 * * * docker image prune -a\n", nil
	}
	rep, _ = c.Run(context.Background())
	if r := find(rep, "", "prune"); r == nil || r.Status != OK {
		t.Errorf("a build cache prune and a commented line are harmless: %+v", r)
	}
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = []string{"ghcr.io/pocket-id/*"}
	c.M.Hosts["heracles"].Maintenance.Prune.Mode = manifest.ModeOff
	if rep, _ = c.Run(context.Background()); !rep.Ready() {
		t.Errorf("a prune task that is off removes nothing: %s", rep.Summary())
	}
}

func TestImageReferencesAreNormalisedLikeDockers(t *testing.T) {
	for in, want := range map[string]string{"nginx": "nginx:latest", "docker.io/library/nginx:1": "nginx:1", "docker.io/gitea/gitea:28": "gitea/gitea:28",
		"ghcr.io/a/b": "ghcr.io/a/b:latest", "registry:5000/x": "registry:5000/x:latest", "x@sha256:abc": "x@sha256:abc", "": ""} {
		if got := Normalize(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestOnlyABackupMayCheckAndALiveServiceChecksItsStandbyContainers(t *testing.T) {
	c := readyHost(t)
	c.Self = "atlas"
	if _, err := c.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "not a backup of group a") {
		t.Errorf("a promotion runs on a backup: %v", err)
	}
	c.Group = "nope"
	if _, err := c.Run(context.Background()); err == nil {
		t.Error("an unknown group")
	}
	// a live service (the hub): only hub-support is started on the backup, so a broken hub-status does not count
	y := strings.Replace(fleet, "services:\n", "services:\n  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {heracles: [hub-support]}, failover: a}\n", 1)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	c = readyHost(t)
	c.M = m
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	stat := c.Stat
	c.Stat = func(p string) (fs.FileInfo, error) {
		if p == "/h/docker/hub" {
			return fakeInfo{true}, nil
		}
		return stat(p)
	}
	compose := c.Compose
	c.Compose = func(ctx context.Context, dir string) (Compose, error) {
		if dir == "/h/docker/hub" {
			return ParseComposeJSON([]byte(`{"name":"hub","networks":{"hub_net":{"name":"hub_net","external":true}},
			 "services":{"hub-support":{"image":"hub:1","networks":{"caddy_net":null}},"hub-status":{"image":"hub-status:1","networks":{"hub_net":null}}},"x":1}`))
		}
		return compose(ctx, dir)
	}
	d := c.Docker.(fakeDocker)
	d.images = append(d.images, dockeract.Image{ID: "h", Tags: []string{"hub:1"}})
	c.Docker = d
	rep, _ := c.Run(context.Background())
	if find(rep, "hub/hub-status", "network") != nil || find(rep, "hub/hub-status", "image") != nil {
		t.Error("hub-status is not started by a promotion: not checked")
	}
	if r := find(rep, "hub/hub-support", "image"); r == nil || r.Status != OK {
		t.Errorf("hub-support is: %+v", r)
	}
}

func TestANetworkComposeCreatesItselfIsNotDemanded(t *testing.T) {
	c := readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	c.Compose = func(_ context.Context, dir string) (Compose, error) {
		return ParseComposeJSON([]byte(`{"name":"p","networks":{"inner":{"name":"p_inner"},"default":{"name":"p_default"},"caddy_net":{"name":"caddy_net","external":true}},
			"services":{"s":{"image":"gitea/gitea:28","networks":{"inner":null,"default":null,"caddy_net":null}}}}`))
	}
	rep, _ := c.Run(context.Background())
	for _, r := range rep.Results {
		if r.Check == "network" && (strings.Contains(r.Detail, "p_inner") || strings.Contains(r.Detail, "p_default")) {
			t.Errorf("a project's own network is created by compose up, not a precondition: %+v", r)
		}
	}
	if r := findIn(rep, "gitea/s", "network", "caddy_net"); r == nil || r.Status != OK {
		t.Errorf("the external one is checked: %+v", r)
	}
}

func TestAnUnreadableCrontabIsAWarningInAShellAndNotInTheDaemon(t *testing.T) {
	unreadable := func() (string, error) {
		return "", errors.New("crontab -l: exit status 1: crontabs/rootiest/: fopen: Permission denied")
	}
	c := readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	c.Crontab = unreadable
	rep, _ := c.Run(context.Background())
	if r := find(rep, "", "prune"); r == nil || r.Status != Warn || !strings.Contains(r.Detail, "cannot be read") {
		t.Errorf("from a shell it is a warning: %+v", r)
	}
	// the daemon runs without the privilege to read it: not a finding, and it does not claim to have looked
	c = readyHost(t)
	c.M.Hosts["heracles"].Maintenance.Prune.CIImageTags = nil
	c.Crontab, c.CrontabBlind = unreadable, true
	rep, _ = c.Run(context.Background())
	r := find(rep, "", "prune")
	if r == nil || r.Status != OK || strings.Contains(r.Detail, "or the crontab would") || !strings.Contains(r.Detail, "not readable") {
		t.Errorf("in the daemon it is told as a note: %+v", r)
	}
	if !rep.Ready() || len(rep.Warnings()) != 0 {
		t.Errorf("nothing to warn about: %s", rep.Summary())
	}
	// a prune task that would remove an image is still a failure there
	c = readyHost(t)
	c.Crontab, c.CrontabBlind = unreadable, true
	if rep, _ = c.Run(context.Background()); rep.Ready() {
		t.Errorf("ci_image_tags still fails: %s", rep.Summary())
	}
}

// A group's second backup runs the same check (docs/rollout/second-backup.md): with iolaus after heracles, the check runs there as on heracles, and its report is
// about iolaus.
func TestASecondBackupMayCheck(t *testing.T) {
	c := readyHost(t)
	y := strings.NewReplacer("  atlas: {tailnet: 100.64.0.1, role: worker}\n", "  atlas: {tailnet: 100.64.0.1, role: worker}\n  iolaus: {tailnet: 100.64.0.5, role: worker}\n",
		"a: {home: atlas, backups: [heracles]}", "a: {home: atlas, backups: [heracles, iolaus], marker: docker/failover/PROMOTED-A}",
		"fallbacks: [heracles]", "fallbacks: [heracles, iolaus]").Replace(fleet)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	c.M, c.Self = m, "iolaus"
	rep, err := c.Run(context.Background())
	if err != nil || rep.Host != "iolaus" || len(rep.Results) == 0 {
		t.Errorf("the check runs on the second backup: %v %+v", err, rep)
	}
}

func TestDigestRef(t *testing.T) {
	for in, want := range map[string]string{
		"vaultwarden/server:1.37.4@sha256:abc": "vaultwarden/server@sha256:abc",
		"registry.io:5000/x/y:v1@sha256:abc":   "registry.io:5000/x/y@sha256:abc",
		"x/y@sha256:abc":                       "x/y@sha256:abc",
		"gitea/gitea:28":                       "gitea/gitea:28",
		"registry.io:5000/x/y":                 "registry.io:5000/x/y",
	} {
		if got := digestRef(in); got != want {
			t.Errorf("digestRef(%q) = %q, want %q", in, got, want)
		}
	}
}

// The prune check matches ci_image_tags against an image's repository, also when the compose file pins name:tag@sha256:... (hermes #256).
func TestThePruneCheckMatchesADigestPinnedRepository(t *testing.T) {
	c := readyHost(t)
	var got []string
	add := func(label, check string, st Status, format string, a ...any) {
		if st == Fail {
			got = append(got, label+": "+fmt.Sprintf(format, a...))
		}
	}
	c.checkPrune(map[string]string{"git.rootiest.dev/rootiest/build-ci:1.2@sha256:abc": "runner"}, add)
	if len(got) != 1 || !strings.Contains(got[0], "runner: ") || !strings.Contains(got[0], "*-ci") {
		t.Errorf("a pinned CI image the prune task would remove: %v", got)
	}
}

// A service that keeps data and gets no copy of it on this backup would start on whatever is there: not ready, unless the manifest says it is meant.
func TestAServiceWithDataAndNoCopyHereIsNotReady(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(s *manifest.Service)
		want Status // "" when nothing is said
	}{
		"no replica":        {func(s *manifest.Service) { s.Replica = nil }, Fail},
		"nothing installed": {func(s *manifest.Service) { s.Replica.Install = false }, Fail},
		"copied elsewhere":  {func(s *manifest.Service) { s.Replica.To = []string{"prometheus"} }, Fail},
		"meant":             {func(s *manifest.Service) { s.Replica, s.StandbyCopy = nil, manifest.NoStandbyCopy }, ""},
		"no data":           {func(s *manifest.Service) { s.Replica, s.Data = nil, nil }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c2 := readyHost(t)
			s := c2.M.Services["gitea"]
			c.edit(&s)
			c2.M.Services["gitea"] = s
			for _, known := range []bool{true, false} { // with the replica records, and without a state database
				if !known {
					c2.Refreshed = nil
				}
				rep, err := c2.Run(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				r := find(rep, "gitea", "data")
				if (r == nil) != (c.want == "") || r != nil && r.Status != c.want {
					t.Errorf("records %v: %+v, want %q", known, r, c.want)
				}
			}
		})
	}
}

// The home's image under another tag than the compose file here names is skew, as another image of the same tag is: a takeover waits for it.
func TestAnotherTagOnTheHomeIsSkew(t *testing.T) {
	c := readyHost(t)
	home := map[string]string{"gitea/gitea:28.3.2": "sha256:gitea2", "kutt-server:latest": "sha256:kutt1", "ghcr.io/pocket-id/pocket-id:v2": "sha256:pid1"}
	c.HomeImages = func(context.Context) (map[string]string, error) { return home, nil }
	rep, _ := c.Run(context.Background())
	if r := findIn(rep, "gitea", "skew", "gitea/gitea:28.3.2"); r == nil || r.Status != Warn || !strings.Contains(r.Detail, "names gitea/gitea:28,") {
		t.Errorf("%+v", rep.Results)
	}
	home["gitea/gitea:28"] = "sha256:gitea1"
	rep, _ = c.Run(context.Background())
	if r := find(rep, "gitea", "skew"); r != nil {
		t.Errorf("the home runs the tag named here: %+v", r)
	}
	delete(home, "gitea/gitea:28")
	delete(home, "gitea/gitea:28.3.2")
	rep, _ = c.Run(context.Background())
	if r := find(rep, "gitea", "skew"); r != nil {
		t.Errorf("a service the home does not run says nothing: %+v", r)
	}
}
