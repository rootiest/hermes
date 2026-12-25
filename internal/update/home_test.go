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
	// the manifest's update.archive limits what is archived, and so what a rollback restores (hermes #349); the others keep their data entries
	h.Archive = func(s string) []string {
		if s == "pocket-id" {
			return []string{"docker/pocket-id/data/pocket-id.db", "docker/pocket-id/data/conf/"}
		}
		return nil
	}
	p, err = h.Plan(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range p.Items {
		got[it.Service] = it
	}
	if it := got["pocket-id"]; strings.Join(it.Paths, ",") != "docker/pocket-id/data/pocket-id.db,docker/pocket-id/data/conf" || !it.Scoped {
		t.Errorf("update.archive: %+v", it)
	}
	if it := got["memos"]; strings.Join(it.Paths, ",") != "docker/memos/data" || it.Scoped {
		t.Errorf("without update.archive: %+v", it)
	}
	h.Archive = nil
	// named, a locked service is updated within its tag; naming limits the plan
	p, err = h.Plan(context.Background(), []string{"gitea"})
	if err != nil || len(p.Items) != 1 || p.Items[0].Action != HomeUpdate {
		t.Errorf("gitea named: %v %+v", err, p.Items)
	}
	if _, err := h.Plan(context.Background(), []string{"nope"}); err == nil {
		t.Error("a service that is not in the group is an error")
	}
}

// A service with no healthcheck and no health.http is updated when the manifest gives it a health.tcp (the Portainer agent): the port it listens
// on, at this host's tailnet address, is what an update waits for; the new version counts as not healthy when nothing accepts a connection there.
func TestAHealthTCPIsWhatAnUpdateWaitsFor(t *testing.T) {
	uses := []standby.Use{{Service: "portainer-agent", Compose: "portainer_agent", Ref: "portainer/agent:latest"}}
	h := &HomePlanner{Self: "atlas",
		Uses: func(context.Context) ([]standby.Use, []standby.Result, error) { return uses, nil, nil },
		Running: func(context.Context, string, string) (Running, error) {
			return Running{Container: "portainer_agent", ImageID: "sha256:a1", Digests: []string{"portainer/agent@sha256:a1"}, State: "running"}, nil
		},
		Remote:     func(context.Context, string) (string, error) { return "docker.io/portainer/agent@sha256:a2", nil },
		Locked:     func(string) string { return "" },
		HealthHTTP: func(string) string { return "" },
		Paths:      func(string) []string { return nil },
	}
	p, err := h.Plan(context.Background(), nil)
	if err != nil || len(p.Items) != 1 || p.Items[0].Action != HomeNoHealth {
		t.Fatalf("without health.tcp it is not updated: %v %+v", err, p.Items)
	}
	h.HealthTCP = func(string) string { return "100.64.0.1:9001" }
	p, err = h.Plan(context.Background(), nil)
	if err != nil || len(p.Items) != 1 || p.Items[0].Action != HomeUpdate || p.Items[0].Health != "tcp:100.64.0.1:9001" {
		t.Fatalf("with it, it is: %v %+v", err, p.Items)
	}

	f := &fakeDocker{tags: map[string]string{"gitea/gitea:28": "sha256:old"}, running: "sha256:old"}
	u, r := updaterFor(t, f, "")
	var asked []string
	u.Steps.TCP = func(_ context.Context, addr string) error {
		asked = append(asked, addr)
		if f.running == "sha256:new" && f.healthy {
			return nil
		}
		return errors.New("connection refused")
	}
	it := giteaItem
	it.Health = "tcp:100.64.0.1:9001"
	if names := strings.Join(u.PlanFor("x", it).Names(), " | "); !strings.Contains(names, "wait for 100.64.0.1:9001 to accept a connection") {
		t.Errorf("the wait: %s", names)
	}
	f.healthy = true
	if res, err := r.Run(context.Background(), u.PlanFor("update-a-gitea-tcp1", it)); err != nil || res.Status != state.PlanDone {
		t.Fatalf("a port that accepts: %v %+v", err, res)
	}
	if len(asked) == 0 || asked[0] != "100.64.0.1:9001" {
		t.Errorf("it dialed %v", asked)
	}
	f.healthy, f.running, f.tags["gitea/gitea:28"] = false, "sha256:old", "sha256:old"
	if res, err := r.Run(context.Background(), u.PlanFor("update-a-gitea-tcp2", it)); err != nil || res.Status != state.PlanUndone {
		t.Fatalf("a port that accepts nothing rolls back: %v %+v", err, res)
	}
	if f.running != "sha256:old" {
		t.Error("the old version runs again")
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
	// stop the new version, point the tag back, restore the data with everything stopped, start the old version
	want := "up sha256:new,stop,tag gitea/gitea:28=sha256:old,stop,restore,up sha256:old"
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

// A service's compose project (hermes #276): its database's data folder is archived with its data, and the rest of the project that runs is
// stopped with it, so that the archive is a copy of data nothing writes; a database the update cannot archive is NOBACKUP.
func TestAnUpdateStopsTheProjectAndArchivesItsDatabase(t *testing.T) {
	home := "/home/u"
	projects := map[string]standby.Compose{
		home + "/docker/joplin": {Services: map[string]standby.ComposeService{
			"joplin-app": {Image: "joplin/server:3"},
			"joplin-db": {Image: "postgres:16.16@sha256:aa", Volumes: []standby.ComposeVolume{
				{Type: "bind", Source: home + "/docker/joplin/data/postgres", Target: "/var/lib/postgresql/data"}}},
		}},
		home + "/docker/immich": {Services: map[string]standby.ComposeService{
			"immich-server": {Image: "ghcr.io/immich-app/immich-server:v3", Volumes: []standby.ComposeVolume{{Type: "bind", Source: home + "/docker/immich/library", Target: "/usr/src/app/upload"}}},
			"database": {Image: "ghcr.io/immich-app/postgres:14-vectorchord0.4.3", Volumes: []standby.ComposeVolume{
				{Type: "bind", Source: home + "/docker/immich/postgres", Target: "/var/lib/postgresql/data"}}},
			"redis":   {Image: "docker.io/valkey/valkey:9"},
			"ml":      {Image: "ghcr.io/immich-app/immich-machine-learning:v3"},
			"stopped": {Image: "busybox"},
		}},
		home + "/docker/librechat": {Services: map[string]standby.ComposeService{
			"api": {Image: "ghcr.io/librechat-ai/librechat:v0.8.8"},
			"vectordb": {Image: "pgvector/pgvector:0.8.7-pg15", Volumes: []standby.ComposeVolume{
				{Type: "volume", Source: "pgdata2", Target: "/var/lib/postgresql/data"}}},
		}},
		home + "/docker/caddy": {Services: map[string]standby.ComposeService{"caddy": {Image: "caddy:2"}, "helper": {Image: "alpine:3"}}},
	}
	uses := []standby.Use{
		{Service: "joplin", Compose: "joplin-app", Dir: home + "/docker/joplin", Ref: "joplin/server:3"},
		{Service: "immich", Compose: "immich-server", Dir: home + "/docker/immich", Ref: "ghcr.io/immich-app/immich-server:v3"},
		{Service: "librechat", Compose: "api", Dir: home + "/docker/librechat", Ref: "ghcr.io/librechat-ai/librechat:v0.8.8"},
		{Service: "caddy", Compose: "caddy", Dir: home + "/docker/caddy", Ref: "caddy:2"},
	}
	run := func(c string) Running {
		r := Running{Container: c, ImageID: "sha256:old-" + c, Digests: []string{"x/" + c + "@sha256:old"}, Healthy: c != "redis", State: "running"}
		if c == "stopped" {
			r.State = "exited"
		}
		return r
	}
	paths := map[string][]string{"joplin": {"docker/joplin/data/postgres"}}
	h := &HomePlanner{Self: "atlas", HomeDir: home,
		Uses:       func(context.Context) ([]standby.Use, []standby.Result, error) { return uses, nil, nil },
		Running:    func(_ context.Context, _, c string) (Running, error) { return run(c), nil },
		Remote:     func(_ context.Context, ref string) (string, error) { return imageRepoAt(ref, "new"), nil },
		Locked:     func(string) string { return "" },
		HealthHTTP: func(string) string { return "" },
		Paths:      func(s string) []string { return paths[s] },
		Compose:    func(_ context.Context, dir string) (standby.Compose, error) { return projects[dir], nil },
	}
	p, err := h.Plan(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]HomeItem{}
	for _, it := range p.Items {
		got[it.Service] = it
	}
	if it := got["joplin"]; it.Action != HomeUpdate || strings.Join(it.Paths, ",") != "docker/joplin/data/postgres" ||
		strings.Join(it.With, ",") != "joplin-db" || strings.Join(it.Wait, ",") != "joplin-db" {
		t.Errorf("joplin's database is stopped with it, and archived once: %+v", it)
	}
	if it := got["immich"]; it.Action != HomeUpdate || strings.Join(it.Paths, ",") != "docker/immich/postgres" ||
		strings.Join(it.With, ",") != "database,ml,redis" || strings.Join(it.Wait, ",") != "database,ml" {
		t.Errorf("a database the manifest does not list is archived too, and the running project is stopped (redis has no healthcheck): %+v", it)
	}
	if it := got["librechat"]; it.Action != HomeNoBackup || !strings.Contains(it.Detail, "vectordb keeps its data in the Docker volume pgdata2") {
		t.Errorf("a database in a volume cannot be archived: %+v", it)
	}
	if it := got["caddy"]; it.Action != HomeUpdate || len(it.With) != 0 || len(it.Paths) != 0 {
		t.Errorf("an update that archives nothing stops its own compose service alone: %+v", it)
	}
	// update.archive limits the service's own data, never its database's
	h.Archive = func(s string) []string {
		if s == "joplin" {
			return []string{"docker/joplin/data/conf"}
		}
		return nil
	}
	if p, err = h.Plan(context.Background(), []string{"joplin"}); err != nil || len(p.Items) != 1 {
		t.Fatalf("joplin named: %v %+v", err, p.Items)
	}
	if it := p.Items[0]; strings.Join(it.Paths, ",") != "docker/joplin/data/conf,docker/joplin/data/postgres" || !it.Scoped ||
		strings.Join(it.With, ",") != "joplin-db" {
		t.Errorf("joplin's database is archived beside its update.archive: %+v", it)
	}
}

// An update that archives nothing still recreates the containers in the updated one's network, directly or through another: left running, they keep
// the old container's network, where nothing reaches them (ha-tailnet's relay on Hestia, 2026-12-16). Updating one of them leaves the owner alone.
func TestAnUpdateRecreatesWhatSharesItsNetwork(t *testing.T) {
	cfg, err := standby.ParseComposeJSON([]byte(`{"name":"ha-tailnet","services":{
		"ts":{"image":"tailscale/tailscale:v1"},
		"relay":{"image":"nginx:1","network_mode":"service:ts"},
		"exporter":{"image":"exporter:1","network_mode":"service:relay"},
		"stopped":{"image":"busybox:1","network_mode":"service:ts"},
		"host":{"image":"busybox:1","network_mode":"host"},
		"loop-a":{"image":"busybox:1","network_mode":"service:loop-b"},
		"loop-b":{"image":"busybox:1","network_mode":"service:loop-a"},
		"other":{"image":"alpine:3"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	h := &HomePlanner{Self: "hestia", HomeDir: "/home/u",
		Uses: func(context.Context) ([]standby.Use, []standby.Result, error) {
			var uses []standby.Use
			for _, c := range []string{"ts", "relay", "other"} {
				uses = append(uses, standby.Use{Service: "ha-tailnet", Compose: c, Dir: "/home/u/docker/ha-tailnet", Ref: cfg.Services[c].Image})
			}
			return uses, nil, nil
		},
		Running: func(_ context.Context, _, c string) (Running, error) {
			r := Running{Container: "c-" + c, ImageID: "sha256:old", Digests: []string{"x@sha256:old"}, Healthy: c != "exporter", State: "running"}
			if c == "stopped" {
				r.State = "exited"
			}
			return r, nil
		},
		Remote:     func(_ context.Context, ref string) (string, error) { return imageRepoAt(ref, "new"), nil },
		Locked:     func(string) string { return "" },
		HealthHTTP: func(string) string { return "" },
		Paths:      func(string) []string { return nil },
		Compose:    func(context.Context, string) (standby.Compose, error) { return cfg, nil },
	}
	p, err := h.Plan(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct{ with, wait string }{
		{"exporter,relay", "c-relay"}, // ts: what runs in its network, the stopped one and the rest of the project left alone
		{"exporter", ""},              // relay: what runs in its network through it, not ts, which owns it
		{"", ""},
	} {
		it := p.Items[i]
		if it.Action != HomeUpdate || strings.Join(it.With, ",") != want.with || strings.Join(it.Wait, ",") != want.wait || len(it.Paths) != 0 {
			t.Errorf("%s: want with %q and wait %q: %+v", it.Compose, want.with, want.wait, it)
		}
	}
}

func imageRepoAt(ref, digest string) string {
	return strings.SplitN(ref, ":", 2)[0] + "@sha256:" + digest
}

// The project stopped with the service is started with it, each of its health checks is waited for before the commit, and a rollback starts
// them all on the restored data.
func TestAnUpdateWithItsProjectStopsStartsAndWaitsForAll(t *testing.T) {
	f := &fakeDocker{tags: map[string]string{"gitea/gitea:28": "sha256:old"}, healthy: false, running: "sha256:old"}
	u, r := updaterFor(t, f, "")
	it := giteaItem
	it.With, it.Wait = []string{"db", "cache"}, []string{"db"}
	plan := u.PlanFor("update-a-gitea-5", it)
	names := strings.Join(plan.Names(), " | ")
	for _, want := range []string{"stop docker/gitea (gitea, db, cache)", "start docker/gitea (gitea, db, cache)", "wait for gitea to be healthy | wait for db to be healthy"} {
		if !strings.Contains(names, want) {
			t.Errorf("want %q in %s", want, names)
		}
	}
	if last := plan.Steps[len(plan.Steps)-1]; !last.Commit || !strings.Contains(last.Name, "db") {
		t.Errorf("the commit is the last health wait: %+v", last.Name)
	}
	res, err := r.Run(context.Background(), plan)
	if err != nil || res.Status != state.PlanUndone {
		t.Fatalf("not healthy, it is rolled back: %v %+v", err, res)
	}
}

func TestIsDatabaseAndWhereItKeepsItsData(t *testing.T) {
	for ref, want := range map[string]bool{"postgres:16": true, "ghcr.io/immich-app/postgres:14-vectorchord": true, "pgvector/pgvector:0.8.7": true,
		"mongo:8.0.20": true, "couchdb:3.5.3": true, "mariadb:11": true, "docker.io/library/mysql:8": true,
		"valkey/valkey:9": false, "redis:7": false, "joplin/server:3": false, "ghcr.io/mongo-express/x:1": false} {
		if IsDatabase(ref) != want {
			t.Errorf("IsDatabase(%q) = %v", ref, !want)
		}
	}
	db := func(v ...standby.ComposeVolume) standby.ComposeService {
		return standby.ComposeService{Image: "postgres:16", Volumes: v}
	}
	for _, c := range []struct {
		s         standby.ComposeService
		dirs, why string
	}{
		{db(standby.ComposeVolume{Type: "bind", Source: "/h/docker/x/pg", Target: "/var/lib/postgresql/data"}, standby.ComposeVolume{Type: "bind", Source: "/h/docker/x/init", Target: "/docker-entrypoint-initdb.d"}), "docker/x/pg", ""},
		{db(standby.ComposeVolume{Type: "bind", Source: "/h/docker/x/pgdata", Target: "/pgdata"}), "docker/x/pgdata", ""},
		{db(standby.ComposeVolume{Type: "bind", Source: "/srv/pg", Target: "/var/lib/postgresql/data"}), "", "in /srv/pg, outside the home directory"},
		{db(standby.ComposeVolume{Type: "volume", Target: "/data/db"}), "", "in an anonymous volume at /data/db"},
		{db(), "", "in no folder the compose file mounts from the home directory (inside the container?)"},
	} {
		dirs, why := DatabaseData(c.s, "/h")
		if strings.Join(dirs, ",") != c.dirs || why != c.why {
			t.Errorf("%+v: %v %q, want %s %q", c.s.Volumes, dirs, why, c.dirs, c.why)
		}
	}
	if got := strings.Join(addPath([]string{"docker/x/data/a.db", "docker/y"}, "docker/x/data"), ","); got != "docker/y,docker/x/data" {
		t.Errorf("a folder replaces the paths it holds: %s", got)
	}
	if got := strings.Join(addPath([]string{"docker/x"}, "docker/x/pg"), ","); got != "docker/x" {
		t.Errorf("a path already held is not added: %s", got)
	}
}

func TestTheBudgetCoversEveryHealthWait(t *testing.T) {
	u := Updater{}
	if got := u.Budget(HomeItem{}, false); got != 35*time.Minute {
		t.Errorf("one service: pull 15m, archive and restore 10m, health 5m, and 5m after a rollback: %s", got)
	}
	if got := u.Budget(HomeItem{Wait: []string{"db"}}, true); got != 60*time.Minute {
		t.Errorf("with a sidecar's health wait and the standby's pull: %s", got)
	}
}

// hermes #284: the images of one project are updated by one plan: one stop, one archive, one start, each image's health judged once.
func TestTheImagesOfOneProjectAreUpdatedTogether(t *testing.T) {
	f := &fakeDocker{tags: map[string]string{}, running: "sha256:old"}
	u, _ := updaterFor(t, f, t.TempDir())
	server := HomeItem{Service: "immich", Compose: "immich-server", Dir: "docker/immich", Ref: "ghcr.io/immich-app/immich-server:v3", Container: "immich_server",
		OldID: "sha256:s", From: "ghcr.io/immich-app/immich-server@sha256:s2", Health: "docker", Paths: []string{"docker/immich/postgres"},
		With: []string{"database", "immich-machine-learning"}, Wait: []string{"immich_machine_learning", "immich_postgres"}, Action: HomeUpdate}
	ml := HomeItem{Service: "immich", Compose: "immich-machine-learning", Dir: "docker/immich", Ref: "ghcr.io/immich-app/immich-machine-learning:v3",
		Container: "immich_machine_learning", OldID: "sha256:m", From: "ghcr.io/immich-app/immich-machine-learning@sha256:m2", Health: "docker",
		Paths: []string{"docker/immich/postgres"}, With: []string{"database", "immich-server"}, Wait: []string{"immich_postgres", "immich_server"}, Action: HomeUpdate}
	other := giteaItem
	held := ml
	held.Action = HomeNoBackup
	batches := Batches([]HomeItem{server, other, held, ml})
	if len(batches) != 2 || len(batches[0]) != 2 || batches[0][1].Compose != "immich-machine-learning" || batches[1][0].Service != "gitea" {
		t.Fatalf("one batch per project, the updates only: %+v", batches)
	}
	names := u.PlanForAll("update-a-immich-1", batches[0]).Names()
	count := func(prefix string) int {
		n := 0
		for _, s := range names {
			if strings.HasPrefix(s, prefix) {
				n++
			}
		}
		return n
	}
	joined := strings.Join(names, " | ")
	for prefix, want := range map[string]int{"pull ": 2, "keep ": 2, "stop ": 1, "back up ": 1, "start ": 1, "put up ": 1, "point ": 2,
		"wait for immich_server": 1, "wait for immich_machine_learning": 1, "wait for immich_postgres": 1} {
		if got := count(prefix); got != want {
			t.Errorf("%q: %d steps, want %d:\n%s", prefix, got, want, joined)
		}
	}
	if !strings.Contains(joined, "back up docker/immich/postgres to "+u.Archive("update-a-immich-1")) {
		t.Errorf("the data is archived once: %s", joined)
	}
	if u.BudgetAll(batches[0], false) <= u.Budget(server, false) {
		t.Error("the budget covers every image")
	}
}
