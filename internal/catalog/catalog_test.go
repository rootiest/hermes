// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const testManifest = `
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: worker, edge: true}
  beta:  {tailnet: 100.64.0.2, role: witness}
  gamma: {tailnet: 100.64.0.3, role: worker}
services:
  git:
    name: Git forge
    logo: rootiest-gitea
    icons: {favicon: rootiest-gitea}
    compose: docker/git
    home: gamma
    fallbacks: [alpha, beta]
    criticality: high
    version_lock: {image: "gitea/gitea:28.1.0"}
    edge: {hostnames: [git.example.com]}
  proxy:
    compose: docker/caddy
    compose_on: {beta: docks/caddy}
    live: [alpha, beta]
    public_ports: [80, 443]
`

func testMan(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(testManifest))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

// container builds a Docker inspect document.
func container(name, image, project, dir, restart string, binds map[string][]map[string]string, mounts ...string) map[string]any {
	labels := map[string]string{}
	if project != "" {
		labels["com.docker.compose.project"] = project
		labels["com.docker.compose.project.working_dir"] = dir
	}
	var ms []map[string]string
	for _, m := range mounts {
		ms = append(ms, map[string]string{"Source": m})
	}
	return map[string]any{
		"Id": "id-" + name, "Name": "/" + name, "Image": "sha256:" + name,
		"State":  map[string]any{"Status": "running", "StartedAt": "2026-10-16T01:02:03.5Z", "Health": map[string]string{"Status": "healthy"}},
		"Config": map[string]any{"Image": image, "Labels": labels, "Env": []string{"SECRET=do-not-read"}},
		"HostConfig": map[string]any{
			"Memory": 134217728, "RestartPolicy": map[string]string{"Name": restart}, "PortBindings": binds,
		},
		"Mounts":          ms,
		"NetworkSettings": map[string]any{"Networks": map[string]any{"caddy_net": map[string]string{}}},
	}
}

// fakeDocker serves the given inspect documents over a Unix socket and returns a client for it.
func fakeDocker(t *testing.T, cs ...map[string]any) *Docker {
	t.Helper()
	dir, err := os.MkdirTemp("", "hd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	var list []map[string]string
	for _, c := range cs {
		id := c["Id"].(string)
		byID[id] = c
		list = append(list, map[string]string{"Id": id})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(list) })
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"Version":"29.0.0"}`)) })
	mux.HandleFunc("/containers/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/containers/")
		id, what, _ := strings.Cut(rest, "/")
		c, ok := byID[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		switch what {
		case "json":
			json.NewEncoder(w).Encode(c)
		case "stats":
			w.Write([]byte(`{"memory_stats":{"usage":300,"stats":{"inactive_file":100}}}`))
		}
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return NewDocker(sock)
}

func tailBind(port string) map[string][]map[string]string {
	return map[string][]map[string]string{"3000/tcp": {{"HostIp": "100.64.0.3", "HostPort": port}}}
}

func TestCollect(t *testing.T) {
	d := fakeDocker(t,
		container("gitea", "gitea/gitea:28.1.0", "git", "/home/u/docker/git", "unless-stopped", tailBind("3675"), "/var/run/docker.sock"),
		container("stray", "nginx", "stray", "/home/u/docker/stray", "no", map[string][]map[string]string{"80/tcp": {{"HostIp": "", "HostPort": "8080"}}}),
		container("hassio_dns", "ha/dns", "", "", "no", nil),
		container("GITEA-ACTIONS-TASK-1-x", "runner", "", "", "no", nil),
	)
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	snap, err := Collect(context.Background(), d, Options{
		Self: "gamma", Home: "/home/u", Manifest: testMan(t), Proc: t.TempDir(), Version: "test", Memory: true, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.TakenAt.Equal(now) || snap.Host.Name != "gamma" || snap.Host.DockerVersion != "29.0.0" || snap.Host.Hermes != "test" {
		t.Errorf("host facts: %+v at %v", snap.Host, snap.TakenAt)
	}
	byID := map[string]Service{}
	for _, s := range snap.Services {
		byID[s.ID] = s
	}
	if len(byID) != 4 {
		t.Fatalf("services = %d, want 4: %+v", len(byID), snap.Services)
	}

	git := byID["git"]
	if !git.Declared || !git.Compose || git.Role != RoleOwner || git.Name != "Git forge" || git.Criticality != "high" || git.Logo != "rootiest-gitea" || git.Icons["favicon"] != "rootiest-gitea" || git.Hostnames[0] != "git.example.com" {
		t.Errorf("git: %+v", git)
	}
	c := git.Containers[0]
	if c.Image != "gitea/gitea:28.1.0" || c.Health != "healthy" || c.Restart != "unless-stopped" || !c.DockerSocket || c.MemLimit != 134217728 {
		t.Errorf("git container: %+v", c)
	}
	if c.MemBytes != 200 {
		t.Errorf("memory = %d, want usage minus inactive file = 200", c.MemBytes)
	}
	if c.StartedAt == nil || c.StartedAt.Second() != 3 {
		t.Errorf("started at: %v", c.StartedAt)
	}
	if len(c.Ports) != 1 || c.Ports[0].HostIP != "100.64.0.3" || c.Ports[0].HostPort != 3675 || c.Ports[0].ContainerPort != 3000 || c.Ports[0].Public {
		t.Errorf("ports: %+v", c.Ports)
	}

	if s := byID["stray"]; s.Declared || !s.Compose || len(s.Containers[0].Ports) != 1 || !s.Containers[0].Ports[0].Public {
		t.Errorf("stray: %+v", s)
	}
	if s := byID["hassio_dns"]; s.Compose || s.Declared {
		t.Errorf("a lone container is neither compose nor declared: %+v", s)
	}
	if s := byID["GITEA-ACTIONS-TASK-1-x"]; !s.Containers[0].Ephemeral {
		t.Errorf("CI job container should be ephemeral: %+v", s)
	}

	// Nothing from the container's environment may reach the output.
	b, _ := json.Marshal(snap)
	if strings.Contains(string(b), "do-not-read") {
		t.Error("environment values leaked into the snapshot")
	}
}

func TestRoleOn(t *testing.T) {
	m := testMan(t)
	git, proxy := m.Services["git"], m.Services["proxy"]
	cases := []struct {
		s    manifest.Service
		host string
		want string
	}{
		{git, "gamma", RoleOwner}, {git, "alpha", RoleStandby}, {git, "beta", RoleStandby},
		{proxy, "alpha", RoleLive}, {proxy, "gamma", RoleUnexpected}, {git, "", ""},
	}
	for _, tc := range cases {
		if got := RoleOn(tc.s, tc.host); got != tc.want {
			t.Errorf("RoleOn(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}

func TestReadHost(t *testing.T) {
	proc := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(proc, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("meminfo", "MemTotal:       12288000 kB\nMemFree: 1 kB\nMemAvailable:   10240000 kB\nSwapTotal:       4096000 kB\nSwapFree:        4000000 kB\n")
	write("loadavg", "0.13 0.08 0.07 1/200 1234\n")
	write("uptime", "7989.50 30000.00\n")
	write("sys/kernel/osrelease", "6.8.0-test\n")
	write("sys/net/ipv4/ip_nonlocal_bind", "1\n")
	h := ReadHost(proc, "v")
	if h.MemTotalMB != 12000 || h.MemAvailMB != 10000 || h.SwapTotalMB != 4000 || h.SwapUsedMB != 93 {
		t.Errorf("memory: %+v", h)
	}
	if h.Load != [3]float64{0.13, 0.08, 0.07} || h.UptimeSeconds != 7989 || h.Kernel != "6.8.0-test" {
		t.Errorf("load/uptime/kernel: %+v", h)
	}
	if h.NonlocalBind == nil || !*h.NonlocalBind {
		t.Errorf("ip_nonlocal_bind: %v", h.NonlocalBind)
	}
	if h.DiskTotalGB <= 0 || h.CPUs < 1 {
		t.Errorf("disk/cpu: %+v", h)
	}
}

func TestSelfFrom(t *testing.T) {
	m := testMan(t)
	if got := selfFrom(m, []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("100.64.0.2")}); got != "beta" {
		t.Errorf("self = %q, want beta", got)
	}
	if got := selfFrom(m, []netip.Addr{netip.MustParseAddr("10.0.0.1")}); got != "" {
		t.Errorf("self = %q, want empty", got)
	}
}

func TestCollectUsesPerHostComposeDir(t *testing.T) {
	d := fakeDocker(t, container("caddy", "caddy", "caddy", "/home/u/docks/caddy", "no", nil))
	snap, err := Collect(context.Background(), d, Options{Self: "beta", Home: "/home/u", Manifest: testMan(t), Proc: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if s := snap.Services[0]; s.ID != "proxy" || !s.Declared || s.Role != RoleLive {
		t.Errorf("on beta the proxy lives in docks/caddy: %+v", s)
	}
}

// Two services name the same relative directory on different hosts (every host has docker/runner); the one that belongs on this host wins.
func TestCollectPrefersTheServiceThatBelongsOnThisHost(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(`
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: worker}
  beta:  {tailnet: 100.64.0.2, role: witness}
services:
  runner-a: {compose: docker/runner, home: alpha}
  runner-b: {compose: docker/runner, home: beta}
`))
	if err != nil {
		t.Fatal(err)
	}
	d := fakeDocker(t, container("runner", "r", "runner", "/home/u/docker/runner", "no", nil))
	for self, want := range map[string]string{"alpha": "runner-a", "beta": "runner-b"} {
		snap, err := Collect(context.Background(), d, Options{Self: self, Home: "/home/u", Manifest: m, Proc: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Services[0]; got.ID != want || got.Role != RoleOwner {
			t.Errorf("on %s: id %q role %q, want %s owner", self, got.ID, got.Role, want)
		}
	}
}

func TestCollectAbsoluteComposeDir(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(`
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: witness}
services:
  files: {compose: /var/lib/portainer/compose/15, home: alpha}
`))
	if err != nil {
		t.Fatal(err)
	}
	d := fakeDocker(t, container("files", "f", "files", "/var/lib/portainer/compose/15", "no", nil))
	snap, err := Collect(context.Background(), d, Options{Self: "alpha", Home: "/home/u", Manifest: m, Proc: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Services[0]; got.ID != "files" || !got.Declared {
		t.Errorf("an absolute Compose directory must match: %+v", got)
	}
}

func TestCollectSaysWhenTheManifestWasSigned(t *testing.T) {
	d := fakeDocker(t)
	at := time.Date(2026, 10, 19, 15, 58, 0, 0, time.FixedZone("EDT", -4*3600))
	snap, err := Collect(context.Background(), d, Options{Self: "beta", Home: "/home/u", Proc: t.TempDir(), Signed: at, SHA256: "ffe2"})
	if err != nil {
		t.Fatal(err)
	}
	if s := snap.Host.ManifestSigned; s == nil || !s.Equal(at) || s.Location() != time.UTC {
		t.Errorf("signed: %v", s)
	}
	if snap.Host.ManifestSHA256 != "ffe2" {
		t.Errorf("manifest hash: %q", snap.Host.ManifestSHA256)
	}
	if snap, _ := Collect(context.Background(), d, Options{Self: "beta", Home: "/home/u", Proc: t.TempDir()}); snap.Host.ManifestSigned != nil {
		t.Error("unsigned: absent")
	}
}

// parked is a stopped container of compose service svc (created and never started, as a standby's is).
func parked(name, image, project, dir, svc string, files ...string) map[string]any {
	c := container(name, image, project, dir, "unless-stopped", nil)
	c["State"] = map[string]any{"Status": "created", "StartedAt": "0001-01-01T00:00:00Z"}
	labels := c["Config"].(map[string]any)["Labels"].(map[string]string)
	labels["com.docker.compose.service"] = svc
	if len(files) > 0 {
		labels["com.docker.compose.project.config_files"] = strings.Join(files, ",")
	}
	return c
}

// A standby's parked container reports the image its compose file pins, and its own only when the two differ (hermes #350).
func TestCollectReportsAStandbysPinnedImage(t *testing.T) {
	const pinned = "gitea/gitea:28.5.0@sha256:619803f3"
	home := t.TempDir()
	dir := filepath.Join(home, "docker", "git")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	main := write("compose.yaml", "services:\n  server:\n    image: "+pinned+"\n  db:\n    image: postgres:${PG_TAG}\n  cache:\n    image: valkey/valkey:9.0\n")
	scan := func(self string, cs ...map[string]any) map[string]Container {
		t.Helper()
		snap, err := Collect(context.Background(), fakeDocker(t, cs...), Options{Self: self, Home: home, Manifest: testMan(t), Proc: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]Container{}
		for _, s := range snap.Services {
			for _, c := range s.Containers {
				out[c.Name] = c
			}
		}
		return out
	}
	cs := []map[string]any{
		parked("gitea", "gitea/gitea:28.3.0@sha256:8967", "git", dir, "server", main),
		parked("git-db", "postgres:17", "git", dir, "db", main),             // a variable: left as it is
		parked("git-cache", "valkey/valkey:9.0", "git", dir, "cache", main), // the same image: nothing to add
	}

	// alpha is a fallback of git: its parked containers report what a promotion would run.
	got := scan("alpha", cs...)
	if c := got["gitea"]; c.Image != pinned || c.ContainerImage != "gitea/gitea:28.3.0@sha256:8967" || c.ImageID != "sha256:gitea" {
		t.Errorf("parked gitea: image %q, container image %q, id %q", c.Image, c.ContainerImage, c.ImageID)
	}
	if c := got["git-db"]; c.Image != "postgres:17" || c.ContainerImage != "" {
		t.Errorf("an image through a variable keeps the container's: %+v", c)
	}
	if c := got["git-cache"]; c.Image != "valkey/valkey:9.0" || c.ContainerImage != "" {
		t.Errorf("the same image adds nothing: %+v", c)
	}
	if c := got["gitea"]; c.OwnImage() != "gitea/gitea:28.3.0@sha256:8967" {
		t.Errorf("own image = %q", c.OwnImage())
	}

	// Without the files label, the default compose file in the directory is read.
	if c := scan("alpha", parked("gitea", "gitea/gitea:28.3.0", "git", dir, "server"))["gitea"]; c.Image != pinned || c.ContainerImage != "gitea/gitea:28.3.0" {
		t.Errorf("default compose file: %+v", c)
	}

	// A running standby copy (promoted) is reported as it runs.
	run := container("gitea", "gitea/gitea:28.3.0", "git", dir, "unless-stopped", nil)
	run["Config"].(map[string]any)["Labels"].(map[string]string)["com.docker.compose.service"] = "server"
	if c := scan("alpha", run)["gitea"]; c.Image != "gitea/gitea:28.3.0" || c.ContainerImage != "" {
		t.Errorf("a running container keeps its own image: %+v", c)
	}

	// On the owner a stopped container is not a standby's: it would be started as it is, so its own image stands.
	if c := scan("gamma", cs...)["gitea"]; c.Image != "gitea/gitea:28.3.0@sha256:8967" || c.ContainerImage != "" {
		t.Errorf("owner's stopped container: %+v", c)
	}

	// The image-lock finding still looks at the parked container's own image (drift is unchanged).
	snap, err := Collect(context.Background(), fakeDocker(t, parked("gitea", "gitea/gitea:28.0.0", "git", dir, "server", main)),
		Options{Self: "alpha", Home: home, Manifest: testMan(t), Proc: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var lock string
	for _, d := range Drifts(snap, testMan(t), "alpha") {
		if d.Code == "image-lock" {
			lock = d.Message
		}
	}
	if !strings.Contains(lock, "image is gitea/gitea:28.0.0,") {
		t.Errorf("image-lock should name the parked container's own image: %q", lock)
	}
}
