// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestTheHomesPlanSaysWhatEachServiceGets(t *testing.T) {
	uses := []standby.Use{
		{Service: "pocket-id", Compose: "pocket-id", Ref: "ghcr.io/pocket-id/pocket-id:v2"},
		{Service: "gitea", Compose: "gitea", Ref: "gitea/gitea:28"},
		{Service: "memos", Compose: "memos", Ref: "neosmemo/memos:stable"},
		{Service: "opengist", Compose: "opengist", Ref: "thomiceli/opengist:latest"},
		{Service: "kutt", Compose: "server", Ref: "kutt-server:latest", Built: true},
		{Service: "portainer", Compose: "portainer", Ref: "portainer/portainer-ce:lts"},
		{Service: "tinyauth", Compose: "tinyauth", Ref: "ghcr.io/tinyauthapp/tinyauth:v5"},
		{Service: "hub", Compose: "hub-status", Ref: "rootiest-hub:latest"},
		{Service: "private", Compose: "private", Ref: "ghcr.io/me/private:v1"},
	}
	running := map[string]Running{
		"pocket-id":  {Container: "pocket-id", ImageID: "sha256:p1", Digests: []string{"ghcr.io/pocket-id/pocket-id@sha256:p1"}, Healthy: true, State: "running"},
		"gitea":      {Container: "gitea", ImageID: "sha256:g1", Digests: []string{"gitea/gitea@sha256:g1"}, Healthy: true, State: "running"},
		"memos":      {Container: "memos", ImageID: "sha256:m1", Digests: []string{"neosmemo/memos@sha256:m1"}, State: "running"},
		"opengist":   {Container: "opengist", ImageID: "sha256:o1", Digests: []string{"thomiceli/opengist@sha256:o1"}, State: "running"},
		"portainer":  {Container: "portainer", ImageID: "sha256:x1", Digests: []string{"portainer/portainer-ce@sha256:x1"}, State: "exited"},
		"tinyauth":   {Container: "tinyauth", ImageID: "sha256:t1", Digests: []string{"ghcr.io/tinyauthapp/tinyauth@sha256:t1"}, Healthy: true, State: "running"},
		"hub-status": {Container: "hub-status", ImageID: "sha256:h1", Digests: []string{"rootiest-hub@sha256:h1"}, Healthy: true, State: "running"},
		"private":    {Container: "private", ImageID: "sha256:q1", Healthy: true, State: "running"},
	}
	remote := map[string]string{
		"ghcr.io/pocket-id/pocket-id:v2":  "ghcr.io/pocket-id/pocket-id@sha256:p2",
		"gitea/gitea:28":                  "docker.io/gitea/gitea@sha256:g2",
		"neosmemo/memos:stable":           "docker.io/neosmemo/memos@sha256:m2",
		"thomiceli/opengist:latest":       "docker.io/thomiceli/opengist@sha256:o2",
		"ghcr.io/tinyauthapp/tinyauth:v5": "ghcr.io/tinyauthapp/tinyauth@sha256:t1",
	}
	h := &HomePlanner{Group: "a", Self: "atlas",
		Uses:    func(context.Context) ([]standby.Use, []standby.Result, error) { return uses, nil, nil },
		Running: func(_ context.Context, _, compose string) (Running, error) { return running[compose], nil },
		Remote: func(_ context.Context, ref string) (string, error) {
			if r, ok := remote[ref]; ok {
				return r, nil
			}
			return "", errors.New("no such manifest")
		},
		Locked: func(s string) string {
			if s == "gitea" {
				return "gitea/gitea:28"
			}
			return ""
		},
		HealthHTTP: func(s string) string {
			if s == "memos" {
				return "https://notes.example/healthz"
			}
			return ""
		},
		Paths: func(s string) []string { return []string{"docker/" + s + "/data"} },
	}
	p, err := h.Plan(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]HomeItem{}
	for _, it := range p.Items {
		got[it.Service] = it
	}
	want := map[string]string{"pocket-id": HomeUpdate, "gitea": HomeLocked, "memos": HomeUpdate, "opengist": HomeNoHealth, "kutt": HomeBuilt,
		"portainer": HomeStopped, "tinyauth": HomeCurrent, "hub": HomeBuilt, "private": HomeUnknown}
	for s, a := range want {
		if got[s].Action != a {
			t.Errorf("%s: %s (%s), want %s", s, got[s].Action, got[s].Detail, a)
		}
	}
	if got["pocket-id"].Health != "docker" || got["memos"].Health != "https://notes.example/healthz" || got["pocket-id"].From != "ghcr.io/pocket-id/pocket-id@sha256:p2" {
		t.Errorf("an update knows how to tell it worked and what it pulls: %+v %+v", got["pocket-id"], got["memos"])
	}
	if len(got["pocket-id"].Paths) != 1 || got["pocket-id"].OldID != "sha256:p1" {
		t.Errorf("and what it rolls back to: %+v", got["pocket-id"])
	}
	// named, a locked service is updated within its tag; naming limits the plan
	p, err = h.Plan(context.Background(), []string{"gitea"})
	if err != nil || len(p.Items) != 1 || p.Items[0].Action != HomeUpdate {
		t.Errorf("gitea named: %v %+v", err, p.Items)
	}
	if _, err := h.Plan(context.Background(), []string{"nope"}); err == nil {
		t.Error("a service that is not in the group is an error")
	}
}

// fakeDocker is the home's Docker for a plan: tags, pulls, compose and health, recording what was done in order.
type fakeDocker struct {
	log     []string
	tags    map[string]string // ref -> image ID
	healthy bool              // whether the new version becomes healthy
	running string            // the image ID the container runs
}

func (f *fakeDocker) Up(_ context.Context, dir string, services ...string) error {
	f.running = f.tags["gitea/gitea:28"]
	f.log = append(f.log, "up "+f.running)
	return nil
}
func (f *fakeDocker) Stop(_ context.Context, dir string, services ...string) error {
	f.log = append(f.log, "stop")
	return nil
}

type fakeRoot struct{ log *[]string }

var archiveName = regexp.MustCompile(`tar czf /b/'([^']+)'\.tmp`)

func (r fakeRoot) Run(_ context.Context, mounts []executor.Mount, script string) error {
	switch {
	case strings.Contains(script, "tar czf"):
		*r.log = append(*r.log, "backup")
		name := archiveName.FindStringSubmatch(script)[1] // the archive it writes, which the restore needs to find
		for _, m := range mounts {
			if m.Container == "/b" {
				return os.WriteFile(filepath.Join(m.Host, name), []byte("x"), 0o600)
			}
		}
	case strings.Contains(script, "tar xzpf"):
		*r.log = append(*r.log, "restore")
	}
	return nil
}

func updaterFor(t *testing.T, f *fakeDocker, pages string) (Updater, *executor.Runner) {
	t.Helper()
	home := t.TempDir()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	steps := &executor.Steps{Home: home, Compose: f, Root: fakeRoot{&f.log},
		Health: func(context.Context, string) (string, error) {
			if f.healthy && f.running == "sha256:new" {
				return "healthy", nil
			}
			return "unhealthy", nil
		},
		Sleep: func(context.Context, time.Duration) error { return nil }}
	u := Updater{Group: "a", HomeDir: home, Steps: steps, Pages: pages, HealthTries: 3,
		Pull: func(_ context.Context, from string) error { f.log = append(f.log, "pull "+from); return nil },
		Tag: func(_ context.Context, image, ref string) error {
			if image == "gitea/gitea@sha256:new" {
				image = "sha256:new"
			}
			f.tags[ref] = image
			f.log = append(f.log, "tag "+ref+"="+image)
			return nil
		}}
	return u, &executor.Runner{DB: db}
}

var giteaItem = HomeItem{Service: "gitea", Compose: "gitea", Dir: "docker/gitea", Ref: "gitea/gitea:28", Container: "gitea", OldID: "sha256:old",
	From: "gitea/gitea@sha256:new", Health: "docker", Paths: []string{"docker/gitea/data/gitea/gitea.db"}, Action: HomeUpdate}

func TestAnUpdateRecreatesTheServiceOnTheNewImage(t *testing.T) {
	f := &fakeDocker{tags: map[string]string{"gitea/gitea:28": "sha256:old"}, healthy: true, running: "sha256:old"}
	pages := t.TempDir()
	u, r := updaterFor(t, f, pages)
	res, err := r.Run(context.Background(), u.PlanFor("update-a-gitea-1", giteaItem))
	if err != nil || res.Status != state.PlanDone {
		t.Fatalf("%v %+v", err, res)
	}
	want := "tag gitea/gitea:hermes-prev=sha256:old,pull gitea/gitea@sha256:new,stop,backup,tag gitea/gitea:28=sha256:new,up sha256:new"
	if got := strings.Join(f.log, ","); got != want {
		t.Errorf("the steps:\n got %s\nwant %s", got, want)
	}
	if _, err := os.Stat(filepath.Join(pages, "gitea")); err == nil {
		t.Error("the maintenance page is down at the end")
	}
	if _, err := os.Stat(u.Archive("update-a-gitea-1")); err != nil {
		t.Errorf("the data from before is kept: %v", err)
	}
}

func TestAnUpdateThatIsNotHealthyRollsBack(t *testing.T) {
	f := &fakeDocker{tags: map[string]string{"gitea/gitea:28": "sha256:old"}, healthy: false, running: "sha256:old"}
	pages := t.TempDir()
	u, r := updaterFor(t, f, pages)
	res, err := r.Run(context.Background(), u.PlanFor("update-a-gitea-2", giteaItem))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != state.PlanUndone {
		t.Fatalf("an unhealthy new version is undone: %+v", res)
	}
	// stop the new version, point the tag back, restore the data, start the old version
	want := "up sha256:new,stop,tag gitea/gitea:28=sha256:old,restore,up sha256:old"
	if got := strings.Join(f.log, ","); !strings.HasSuffix(got, want) {
		t.Errorf("the rollback:\n got %s\nwant ...%s", got, want)
	}
	if f.running != "sha256:old" {
		t.Error("the old version runs again")
	}
	if _, err := os.Stat(filepath.Join(pages, "gitea")); err == nil {
		t.Error("the maintenance page is down after the rollback")
	}
}

func TestAnUpdateWithAHealthURLTakesThePageDownFirst(t *testing.T) {
	f := &fakeDocker{tags: map[string]string{"gitea/gitea:28": "sha256:old"}, running: "sha256:old"}
	pages := t.TempDir()
	u, _ := updaterFor(t, f, pages)
	it := giteaItem
	it.Health = "https://notes.example/healthz"
	names := u.PlanFor("update-a-memos-1", it).Names()
	joined := strings.Join(names, " | ")
	if !strings.Contains(joined, "take down gitea's maintenance page | wait for https://notes.example/healthz") {
		t.Errorf("the page is down before a health check through Caddy: %s", joined)
	}
	u.Pages = ""
	if strings.Contains(strings.Join(u.PlanFor("x", it).Names(), " "), "maintenance") {
		t.Error("a host with no maintenance folder puts up no page")
	}
}

// version_lock: a lock on a digest is the target (the registry is not asked), and a lock that names another image than the compose file is
// reported and left alone, even when the service is named.
func TestAVersionLockOnADigestIsWhereTheHomeConverges(t *testing.T) {
	locks := map[string]string{"pocket-id": "ghcr.io/pocket-id/pocket-id@sha256:p2", "memos": "neosmemo/memos@sha256:m1", "gitea": "gitea/gitea:29"}
	h := &HomePlanner{Group: "a", Self: "atlas",
		Uses: func(context.Context) ([]standby.Use, []standby.Result, error) {
			return []standby.Use{{Service: "pocket-id", Compose: "pocket-id", Ref: "ghcr.io/pocket-id/pocket-id:v2"},
				{Service: "memos", Compose: "memos", Ref: "neosmemo/memos:stable"}, {Service: "gitea", Compose: "gitea", Ref: "gitea/gitea:28"}}, nil, nil
		},
		Running: func(_ context.Context, _, c string) (Running, error) {
			return map[string]Running{
				"pocket-id": {ImageID: "sha256:p1", Digests: []string{"ghcr.io/pocket-id/pocket-id@sha256:p1"}, Healthy: true, State: "running"},
				"memos":     {ImageID: "sha256:m1", Digests: []string{"neosmemo/memos@sha256:m1"}, State: "running"},
				"gitea":     {ImageID: "sha256:g1", Digests: []string{"gitea/gitea@sha256:g1"}, Healthy: true, State: "running"},
			}[c], nil
		},
		Remote: func(context.Context, string) (string, error) {
			t.Error("a digest lock does not ask the registry")
			return "", errors.New("no")
		},
		Locked:     func(s string) string { return locks[s] },
		HealthHTTP: func(string) string { return "" },
		Paths:      func(string) []string { return nil },
	}
	p, err := h.Plan(context.Background(), []string{"pocket-id", "memos", "gitea"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]HomeItem{}
	for _, it := range p.Items {
		got[it.Service] = it
	}
	if it := got["pocket-id"]; it.Action != HomeUpdate || it.From != "ghcr.io/pocket-id/pocket-id@sha256:p2" || !strings.Contains(it.Detail, "converges") {
		t.Errorf("off its lock, it converges on it: %+v", it)
	}
	if it := got["memos"]; it.Action != HomeCurrent || it.Detail != "at its version_lock" {
		t.Errorf("at its lock: %+v", it)
	}
	if it := got["gitea"]; it.Action != HomeLocked || !strings.Contains(it.Detail, "change one of them") {
		t.Errorf("a lock on another tag is reported, not acted on, named or not: %+v", it)
	}
}

// A compose file that pins name:tag@sha256:... starts that image, whatever the tag points at: the registry is not asked, the pinned digest is
// compared with the image that runs, and a digest lock is compared with the pinned digest (hermes #256).
func TestADigestPinnedComposeRefIsJudgedByItsDigest(t *testing.T) {
	const (
		vw    = "sha256:efb3cde962015fcc036b2ea625242248611943b27212ebf4392841fb30fad055"
		gitea = "sha256:30777c91aa"
	)
	uses := []standby.Use{
		{Service: "vaultwarden", Compose: "vaultwarden", Ref: "vaultwarden/server:1.37.4@" + vw},
		{Service: "portainer", Compose: "portainer", Ref: "docker.io/portainer/portainer-ce:2.45.3@sha256:x1"},
		{Service: "registry", Compose: "registry", Ref: "localhost:5000/team/app:v1@sha256:l1"},
		{Service: "memos", Compose: "memos", Ref: "neosmemo/memos:0.32.0@sha256:m2"},
		{Service: "gitea", Compose: "gitea", Ref: "gitea/gitea:28.2.0@" + gitea},
		{Service: "pocket-id", Compose: "pocket-id", Ref: "ghcr.io/pocket-id/pocket-id:v2.19.1@sha256:p2"},
		{Service: "tinyauth", Compose: "tinyauth", Ref: "ghcr.io/tinyauthapp/tinyauth:v5.2.0@sha256:t2"},
		{Service: "opengist", Compose: "opengist", Ref: "thomiceli/opengist:1.15.3@sha256:o2"},
	}
	running := map[string]Running{
		"vaultwarden": {ImageID: vw, Digests: []string{"vaultwarden/server@" + vw}, Healthy: true, State: "running"},
		"portainer":   {ImageID: "sha256:x1", Digests: []string{"portainer/portainer-ce@sha256:x1"}, Healthy: true, State: "running"},
		"registry":    {ImageID: "sha256:l1", Digests: []string{"localhost:5000/team/app@sha256:l1"}, Healthy: true, State: "running"},
		"memos":       {ImageID: "sha256:m1", Digests: []string{"neosmemo/memos@sha256:m1"}, Healthy: true, State: "running"},
		"gitea":       {ImageID: gitea, Digests: []string{"gitea/gitea@" + gitea}, Healthy: true, State: "running"},
		"pocket-id":   {ImageID: "sha256:p1", Digests: []string{"ghcr.io/pocket-id/pocket-id@sha256:p1"}, Healthy: true, State: "running"},
		"tinyauth":    {ImageID: "sha256:t1", Digests: []string{"ghcr.io/tinyauthapp/tinyauth@sha256:t1"}, Healthy: true, State: "running"},
		"opengist":    {ImageID: "sha256:o1", Digests: []string{"thomiceli/opengist@sha256:o1"}, Healthy: true, State: "running"},
	}
	locks := map[string]string{
		"gitea":     "gitea/gitea:28.2.0@" + gitea,                   // the compose ref itself, and what runs
		"pocket-id": "ghcr.io/pocket-id/pocket-id:v2.19.1@sha256:p2", // the compose ref itself, not what runs
		"tinyauth":  "ghcr.io/tinyauthapp/tinyauth@sha256:t1",        // another digest than the compose file pins
		"opengist":  "thomiceli/opengist:1.15.3",                     // the compose ref's tag
	}
	h := &HomePlanner{Group: "a", Self: "atlas",
		Uses:    func(context.Context) ([]standby.Use, []standby.Result, error) { return uses, nil, nil },
		Running: func(_ context.Context, _, c string) (Running, error) { return running[c], nil },
		Remote: func(_ context.Context, ref string) (string, error) {
			t.Errorf("a pinned digest does not ask the registry (%s)", ref)
			return "", errors.New("no")
		},
		Locked:     func(s string) string { return locks[s] },
		HealthHTTP: func(string) string { return "" },
		Paths:      func(string) []string { return nil },
	}
	p, err := h.Plan(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]HomeItem{}
	for _, it := range p.Items {
		got[it.Service] = it
	}
	for _, c := range []struct{ service, action, detail, from string }{
		{"vaultwarden", HomeCurrent, "the compose file pins the image that runs", "vaultwarden/server@" + vw},
		{"portainer", HomeCurrent, "the compose file pins the image that runs", "portainer/portainer-ce@sha256:x1"},
		{"registry", HomeCurrent, "the compose file pins the image that runs", "localhost:5000/team/app@sha256:l1"},
		{"memos", HomeUpdate, "the compose file pins neosmemo/memos:0.32.0@sha256:m2, not the image that runs", "neosmemo/memos@sha256:m2"},
		{"gitea", HomeCurrent, "at its version_lock", "gitea/gitea@" + gitea},
		{"pocket-id", HomeUpdate, "version_lock pins ghcr.io/pocket-id/pocket-id:v2.19.1@sha256:p2: the home converges on it", "ghcr.io/pocket-id/pocket-id@sha256:p2"},
		{"tinyauth", HomeLocked, "the compose file names ghcr.io/tinyauthapp/tinyauth:v5.2.0@sha256:t2 but version_lock pins ghcr.io/tinyauthapp/tinyauth@sha256:t1: change one of them (not updated)", ""},
		{"opengist", HomeLocked, "held by version_lock thomiceli/opengist:1.15.3: name it with --service opengist to update it within the tag", ""},
	} {
		it := got[c.service]
		if it.Action != c.action || it.Detail != c.detail || (c.from != "" && it.From != c.from) {
			t.Errorf("%s: %s %q from %q\nwant %s %q from %q", c.service, it.Action, it.Detail, it.From, c.action, c.detail, c.from)
		}
	}
	// named, a service held by a tag lock that matches the compose file's tag goes to the digest the compose file pins
	p, err = h.Plan(context.Background(), []string{"opengist"})
	if err != nil || len(p.Items) != 1 || p.Items[0].Action != HomeUpdate || p.Items[0].From != "thomiceli/opengist@sha256:o2" {
		t.Errorf("opengist named: %v %+v", err, p.Items)
	}
}

// An update of a service whose compose file pins a digest keeps the old image under the bare repository and points the tag, not the digest.
func TestAnUpdateOfADigestPinnedServiceTagsWithoutTheDigest(t *testing.T) {
	f := &fakeDocker{tags: map[string]string{}, running: "sha256:old"}
	u, _ := updaterFor(t, f, "")
	it := giteaItem
	it.Ref = "gitea/gitea:28.2.0@sha256:new"
	names := strings.Join(u.PlanFor("update-a-gitea-3", it).Names(), " | ")
	for _, want := range []string{"as gitea/gitea:hermes-prev", "point gitea/gitea:28.2.0 at gitea/gitea@sha256:new"} {
		if !strings.Contains(names, want) {
			t.Errorf("want %q in %s", want, names)
		}
	}
	it.Ref = "gitea/gitea@sha256:new"
	names = strings.Join(u.PlanFor("update-a-gitea-4", it).Names(), " | ")
	if strings.Contains(names, "point ") || !strings.Contains(names, "as gitea/gitea:hermes-prev") {
		t.Errorf("a ref with a digest and no tag has no tag to point: %s", names)
	}
}

func TestSameDigestComparesTheRepositoryAndTheDigest(t *testing.T) {
	digests := []string{"other/repo@sha256:a", "docker.io/gitea/gitea@sha256:g", "localhost:5000/app@sha256:l"}
	for _, c := range []struct {
		from string
		want bool
	}{
		{"gitea/gitea@sha256:g", true},
		{"gitea/gitea:28.2.0@sha256:g", true},
		{"docker.io/gitea/gitea:28.2.0@sha256:g", true},
		{"gitea/gitea@sha256:a", false},
		{"other/repo@sha256:g", false},
		{"localhost:5000/app:v1@sha256:l", true},
		{"gitea/gitea:28.2.0", false},
	} {
		if got := sameDigest(c.from, digests); got != c.want {
			t.Errorf("sameDigest(%q) = %v, want %v", c.from, got, c.want)
		}
	}
}
