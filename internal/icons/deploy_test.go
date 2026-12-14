// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// iconWorld is a published icons tree and a Pocket ID, both on one TLS server, and a manifest whose targets point at a temporary home.
type iconWorld struct {
	srv       *httptest.Server
	published map[string][]byte // source -> bytes at /icons/<source>
	mu        sync.Mutex
	pocket    map[string][]byte // API path?query -> the image Pocket ID serves
	uploads   []string          // "METHOD path?query key=... file=..."
	ignore    bool              // Pocket ID accepts uploads but keeps the old image
}

func newIconWorld(t *testing.T) *iconWorld {
	w := &iconWorld{published: map[string][]byte{}, pocket: map[string][]byte{}}
	w.srv = httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if src, ok := strings.CutPrefix(r.URL.Path, "/icons/"); ok {
			if b, ok := w.published[src]; ok {
				rw.Write(b)
				return
			}
			http.NotFound(rw, r)
			return
		}
		key := r.URL.Path + "?" + r.URL.RawQuery
		switch r.Method {
		case http.MethodGet:
			if b, ok := w.pocket[key]; ok {
				rw.Write(b)
				return
			}
			http.NotFound(rw, r)
		case http.MethodPost, http.MethodPut:
			f, h, err := r.FormFile("file")
			if err != nil {
				http.Error(rw, err.Error(), http.StatusBadRequest)
				return
			}
			b, _ := io.ReadAll(f)
			w.uploads = append(w.uploads, r.Method+" "+key+" key="+r.Header.Get("X-API-KEY")+" file="+h.Filename)
			if !w.ignore {
				// v3 takes an image under /api/admin and serves it without (v2 paths have no admin part)
				w.pocket[strings.Replace(key, "/api/admin/", "/api/", 1)] = b
			}
			rw.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(w.srv.Close)
	return w
}

func (w *iconWorld) deployer(m *manifest.Manifest, self, home string, docker *dockeract.Fake) *Deployer {
	d := &Deployer{
		M: m, Self: self, Home: home,
		Read:      Reader{Home: home, HTTP: w.srv.Client()},
		Fetch:     &Fetcher{HTTP: w.srv.Client(), PagesURL: w.srv.URL + "/icons/", APIURL: w.srv.URL + "/gitea"},
		ServedBy:  func(string) string { return "atlas" },
		BackupDir: filepath.Join(home, "backups"),
		Now:       func() time.Time { return time.Date(2026, 10, 27, 17, 0, 0, 0, time.UTC) },
	}
	if docker != nil {
		d.Read.Docker, d.Binds = docker, docker
	}
	return d
}

func iconManifest(pocketHost string) *manifest.Manifest {
	return &manifest.Manifest{
		Hosts: map[string]manifest.Host{"atlas": {}, "heracles": {}},
		FailoverGroups: map[string]manifest.FailoverGroup{
			"a": {Home: "atlas", Backups: []string{"heracles"}},
		},
		Services: map[string]manifest.Service{
			"caddy": {Home: "atlas", Failover: manifest.NoFailover, IconTargets: []manifest.IconTarget{
				{Source: "color/rootiest-pages.svg", Verify: &manifest.IconVerify{File: "caddy/pages/favicon.svg"}},
				{Source: "color/raster/rootiest-pages/favicon.ico", Verify: &manifest.IconVerify{File: "caddy/pages/favicon.ico"}},
				{Source: "color/rootiest-nvim.svg", Verify: &manifest.IconVerify{File: "caddy/static/nvim/favicon.svg"}},
			}},
			"kutt": {Home: "atlas", Failover: "a", IconTargets: []manifest.IconTarget{
				{Source: "color/raster/rootiest-links/favicon.ico", Verify: &manifest.IconVerify{Container: "kutt", Path: "/kutt/custom/images/favicon.ico"}},
			}},
			"pocket-id": {Home: "atlas", Failover: "a", Edge: &manifest.Edge{Hostnames: []string{pocketHost}}, IconTargets: []manifest.IconTarget{
				{Source: "color/rootiest-notes.svg", Verify: &manifest.IconVerify{URL: "https://" + pocketHost + "/api/oidc/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=true"}},
				{Source: "color/raster/rootiest-id/favicon.ico", Verify: &manifest.IconVerify{URL: "https://" + pocketHost + "/api/application-images/favicon"}},
			}},
			"hub": {Live: []string{"atlas", "heracles"}, IconTargets: []manifest.IconTarget{
				{Source: "color/rootiest-status.svg", Host: "atlas", Verify: &manifest.IconVerify{URL: "https://" + pocketHost + "/logo.svg"}},
			}},
		},
	}
}

func steps(r *Run) map[string]Step {
	out := map[string]Step{}
	for _, s := range r.Steps {
		out[s.Source] = s
	}
	return out
}

func TestDeployFiles(t *testing.T) {
	w := newIconWorld(t)
	home := t.TempDir()
	m := iconManifest("pocket.test")
	os.MkdirAll(filepath.Join(home, "caddy/pages"), 0o755)
	os.WriteFile(filepath.Join(home, "caddy/pages/favicon.svg"), []byte("<svg>old</svg>"), 0o640)
	os.WriteFile(filepath.Join(home, "caddy/pages/favicon.ico"), []byte("ico"), 0o644)
	os.MkdirAll(filepath.Join(home, "caddy/static/nvim"), 0o755)
	w.published["color/rootiest-pages.svg"] = []byte("<svg>new</svg>")
	w.published["color/raster/rootiest-pages/favicon.ico"] = []byte("ico")
	w.published["color/rootiest-nvim.svg"] = []byte("<svg>nvim</svg>")
	ctx := context.Background()
	d := w.deployer(m, "atlas", home, nil)

	// the plan changes nothing and makes no folder
	run, err := d.Deploy(ctx, "caddy", "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	st := steps(run)
	if st["color/rootiest-pages.svg"].Action != ActionReplace || st["color/raster/rootiest-pages/favicon.ico"].Action != ActionCurrent {
		t.Errorf("plan: %+v", run.Steps)
	}
	if s := st["color/rootiest-nvim.svg"]; s.Action != ActionReplace || s.Old != "" {
		t.Errorf("a file not there yet is replaced, with nothing to back up: %+v", s)
	}
	if b, _ := os.ReadFile(filepath.Join(home, "caddy/pages/favicon.svg")); string(b) != "<svg>old</svg>" {
		t.Error("a plan wrote a file")
	}
	if _, err := os.Stat(d.BackupDir); err == nil {
		t.Error("a plan made a backup folder")
	}

	// applied: the stale and the missing file are written, the old one backed up, the current one left alone
	run, err = d.Deploy(ctx, "caddy", "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, "caddy/pages/favicon.svg")); string(b) != "<svg>new</svg>" {
		t.Errorf("not deployed: %q", b)
	}
	if fi, _ := os.Stat(filepath.Join(home, "caddy/pages/favicon.svg")); fi.Mode().Perm() != 0o640 {
		t.Errorf("the mode was not kept: %v", fi.Mode())
	}
	if b, _ := os.ReadFile(filepath.Join(home, "caddy/static/nvim/favicon.svg")); string(b) != "<svg>nvim</svg>" {
		t.Errorf("a missing file was not written: %q", b)
	}
	wantDir := filepath.Join(home, "backups", "20261027T170000Z-caddy")
	if run.Dir != wantDir {
		t.Errorf("run folder %s", run.Dir)
	}
	st = steps(run)
	if b, _ := os.ReadFile(filepath.Join(run.Dir, st["color/rootiest-pages.svg"].Backup)); string(b) != "<svg>old</svg>" {
		t.Errorf("the old file was not backed up: %q at %s", b, st["color/rootiest-pages.svg"].Backup)
	}
	var rec Run
	b, _ := os.ReadFile(filepath.Join(run.Dir, "deploy.json"))
	if err := json.Unmarshal(b, &rec); err != nil || !rec.Applied || len(rec.Steps) != 3 || steps(&rec)["color/rootiest-pages.svg"].Result != "ok" ||
		steps(&rec)["color/raster/rootiest-pages/favicon.ico"].Action != ActionCurrent {
		t.Errorf("deploy.json: %v %s", err, b)
	}
	if left, _ := filepath.Glob(filepath.Join(home, "caddy/pages/.*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}

	// forced: a current file is written again (same bytes), with a backup; --target limits the run to one
	d.Now = func() time.Time { return time.Date(2026, 10, 27, 18, 0, 0, 0, time.UTC) }
	run, err = d.Deploy(ctx, "caddy", "color/raster/rootiest-pages/favicon.ico", true, true)
	if err != nil || len(run.Steps) != 1 || run.Steps[0].Action != ActionReplace || run.Steps[0].Result != "ok" || run.Steps[0].Backup == "" {
		t.Errorf("forced: %v %+v", err, run)
	}
	if _, err := d.Deploy(ctx, "caddy", "color/nope.svg", false, false); err == nil {
		t.Error("an unknown --target must be an error")
	}
	// a file whose folder is not there is refused: more likely a wrong path than a new folder
	os.RemoveAll(filepath.Join(home, "caddy/static"))
	if run, _ := d.Deploy(ctx, "caddy", "color/rootiest-nvim.svg", false, false); run.Steps[0].Action != ActionRefused || !strings.Contains(run.Steps[0].Reason, "does not exist") {
		t.Errorf("a missing folder: %+v", run.Steps)
	}
}

func TestDeployRefuses(t *testing.T) {
	w := newIconWorld(t)
	home := t.TempDir()
	m := iconManifest("pocket.test")
	for _, s := range []string{"color/rootiest-pages.svg", "color/raster/rootiest-pages/favicon.ico", "color/rootiest-nvim.svg",
		"color/raster/rootiest-links/favicon.ico", "color/rootiest-notes.svg", "color/raster/rootiest-id/favicon.ico", "color/rootiest-status.svg"} {
		w.published[s] = []byte("new " + s)
	}
	ctx := context.Background()
	refused := func(d *Deployer, service, want string) {
		t.Helper()
		run, err := d.Deploy(ctx, service, "", true, false)
		if err != nil {
			t.Fatalf("%s: %v", service, err)
		}
		for _, s := range run.Steps {
			if s.Action != ActionRefused || !strings.Contains(s.Reason, want) {
				t.Errorf("%s %s: want refused (%q), got %s %q", service, s.Source, want, s.Action, s.Reason)
			}
		}
		if run.Dir != "" {
			t.Errorf("%s: a refused run made a folder", service)
		}
	}
	refused(w.deployer(m, "heracles", home, nil), "caddy", "on atlas: run hermes icons deploy there")
	refused(w.deployer(m, "", home, nil), "caddy", "on atlas")
	away := w.deployer(m, "atlas", home, &dockeract.Fake{})
	away.ServedBy = func(string) string { return "heracles" }
	refused(away, "kutt", "group a is served by heracles")
	unknown := w.deployer(m, "atlas", home, &dockeract.Fake{})
	unknown.ServedBy = func(string) string { return "" }
	refused(unknown, "kutt", "is not known here")
	refused(w.deployer(m, "atlas", home, nil), "kutt", "Docker is not available")
	refused(w.deployer(m, "", home, nil), "pocket-id", "ROOTIEST_ID_API_KEY")
	refused(w.deployer(m, "atlas", home, nil), "hub", "a release of its own")
	if _, err := w.deployer(m, "atlas", home, nil).Deploy(ctx, "nope", "", false, false); err == nil {
		t.Error("an unknown service must be an error")
	}
	// caddy is in no group, so the placement does not matter to it
	os.MkdirAll(filepath.Join(home, "caddy/pages"), 0o755)
	unknown.ServedBy = func(string) string { return "" }
	if run, err := unknown.Deploy(ctx, "caddy", "", false, false); err != nil || run.Steps[0].Action != ActionReplace {
		t.Errorf("a service in no group: %v %+v", err, run)
	}
}

func TestDeployBindMount(t *testing.T) {
	w := newIconWorld(t)
	home := t.TempDir()
	m := iconManifest("pocket.test")
	src := filepath.Join(home, "kutt/data/custom")
	os.MkdirAll(filepath.Join(src, "images"), 0o755)
	os.WriteFile(filepath.Join(src, "images/favicon.ico"), []byte("old ico"), 0o644)
	w.published["color/raster/rootiest-links/favicon.ico"] = []byte("new ico")
	// the fake reads the container file from the bind source, as Docker would
	fake := &dockeract.Fake{Binds: map[string]map[string]string{"kutt": {"/kutt/custom": src}}, Files: map[string][]byte{"kutt:/kutt/custom/images/favicon.ico": []byte("old ico")}}
	d := w.deployer(m, "atlas", home, fake)
	d.Read.Docker = bindReader{Fake: fake, src: src}
	run, err := d.Deploy(context.Background(), "kutt", "", true, false)
	if err != nil {
		t.Fatalf("%v %+v", err, run)
	}
	if b, _ := os.ReadFile(filepath.Join(src, "images/favicon.ico")); string(b) != "new ico" {
		t.Errorf("not written through the bind mount: %q", b)
	}
	if run.Steps[0].Backup != "container/kutt/kutt/custom/images/favicon.ico" {
		t.Errorf("backup %s", run.Steps[0].Backup)
	}
	if b, _ := os.ReadFile(filepath.Join(run.Dir, run.Steps[0].Backup)); string(b) != "old ico" {
		t.Errorf("backup holds %q", b)
	}
}

// bindReader reads a kutt container path from the bind source, so a test sees what it wrote.
type bindReader struct {
	*dockeract.Fake
	src string
}

func (r bindReader) ReadFile(_ context.Context, container, p string, _ int64) ([]byte, error) {
	return os.ReadFile(filepath.Join(r.src, strings.TrimPrefix(p, "/kutt/custom")))
}

func TestDeployPocketID(t *testing.T) {
	w := newIconWorld(t)
	host := strings.TrimPrefix(w.srv.URL, "https://")
	m := iconManifest(strings.Split(host, ":")[0])
	// the targets name the server's address with its port
	ps := m.Services["pocket-id"]
	for i := range ps.IconTargets {
		ps.IconTargets[i].Verify.URL = strings.Replace(ps.IconTargets[i].Verify.URL, strings.Split(host, ":")[0], host, 1)
	}
	m.Services["pocket-id"] = ps
	w.published["color/rootiest-notes.svg"] = []byte("<svg>notes</svg>")
	w.published["color/raster/rootiest-id/favicon.ico"] = []byte("id ico")
	logo := "/api/oidc/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=true"
	w.pocket[logo] = []byte("<svg>old notes</svg>")
	w.pocket["/api/application-images/favicon?"] = []byte("id ico")
	home := t.TempDir()
	d := w.deployer(m, "", home, nil)
	d.PocketIDKey = "secret"
	run, err := d.Deploy(context.Background(), "pocket-id", "", true, false)
	if err != nil {
		t.Fatalf("%v %+v", err, run)
	}
	st := steps(run)
	if st["color/rootiest-notes.svg"].Result != "ok" || st["color/raster/rootiest-id/favicon.ico"].Action != ActionCurrent {
		t.Errorf("%+v", run.Steps)
	}
	if len(w.uploads) != 1 || w.uploads[0] != "POST "+logo+" key=secret file=rootiest-notes.svg" {
		t.Errorf("uploads: %q", w.uploads)
	}
	if b, _ := os.ReadFile(filepath.Join(run.Dir, st["color/rootiest-notes.svg"].Backup)); string(b) != "<svg>old notes</svg>" {
		t.Errorf("the old logo was not backed up: %q", b)
	}
	if b := st["color/rootiest-notes.svg"].Backup; b != filepath.Join("url", strings.Split(host, ":")[0], "api/oidc/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo_light-true") {
		t.Errorf("backup name %s", b)
	}

	// an application image is a PUT; an upload Pocket ID does not keep fails the read-back, naming the backup
	w.uploads, w.ignore = nil, true
	w.published["color/raster/rootiest-id/favicon.ico"] = []byte("id ico, new")
	d.Now = func() time.Time { return time.Date(2026, 10, 27, 19, 0, 0, 0, time.UTC) }
	run, err = d.Deploy(context.Background(), "pocket-id", "color/raster/rootiest-id/favicon.ico", true, false)
	if err == nil || !strings.Contains(err.Error(), run.Dir) || !strings.Contains(run.Steps[0].Result, "read back") {
		t.Errorf("a lost upload: %v %+v", err, run)
	}
	if len(w.uploads) != 1 || !strings.HasPrefix(w.uploads[0], "PUT /api/application-images/favicon?") {
		t.Errorf("uploads: %q", w.uploads)
	}
}

// TestDeployPocketIDV3: v3 serves a client's logo at /api/clients/<id>/logo and an application image at /api/application-assets/<kind>,
// and takes new ones under /api/admin; the read-back is at the target's own URL.
func TestDeployPocketIDV3(t *testing.T) {
	w := newIconWorld(t)
	host := strings.TrimPrefix(w.srv.URL, "https://")
	m := iconManifest(strings.Split(host, ":")[0])
	ps := m.Services["pocket-id"]
	for i := range ps.IconTargets {
		u := strings.Replace(ps.IconTargets[i].Verify.URL, strings.Split(host, ":")[0], host, 1)
		u = strings.Replace(u, "/api/oidc/clients/", "/api/clients/", 1)
		ps.IconTargets[i].Verify.URL = strings.Replace(u, "/api/application-images/", "/api/application-assets/", 1)
	}
	m.Services["pocket-id"] = ps
	w.published["color/rootiest-notes.svg"] = []byte("<svg>notes</svg>")
	w.published["color/raster/rootiest-id/favicon.ico"] = []byte("id ico, new")
	w.pocket["/api/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=true"] = []byte("<svg>old notes</svg>")
	w.pocket["/api/application-assets/favicon?"] = []byte("id ico")
	d := w.deployer(m, "", t.TempDir(), nil)
	d.PocketIDKey = "secret"
	run, err := d.Deploy(context.Background(), "pocket-id", "", true, false)
	if err != nil {
		t.Fatalf("%v %+v", err, run)
	}
	st := steps(run)
	if st["color/rootiest-notes.svg"].Result != "ok" || st["color/raster/rootiest-id/favicon.ico"].Result != "ok" {
		t.Errorf("%+v", run.Steps)
	}
	slices.Sort(w.uploads)
	want := []string{
		"POST /api/admin/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=true key=secret file=rootiest-notes.svg",
		"PUT /api/admin/application-assets/favicon? key=secret file=favicon.ico",
	}
	if !slices.Equal(w.uploads, want) {
		t.Errorf("uploads: %q", w.uploads)
	}
}

func TestPocketIDUpload(t *testing.T) {
	for u, want := range map[string]string{
		"https://auth.example/api/oidc/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=false": "POST https://auth.example/api/oidc/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=false",
		"https://auth.example/api/application-images/logo?light=true":                                 "PUT https://auth.example/api/application-images/logo?light=true",
		"https://auth.example/api/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=false":      "POST https://auth.example/api/admin/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=false",
		"https://auth.example/api/application-assets/favicon":                                         "PUT https://auth.example/api/admin/application-assets/favicon",
	} {
		m, target, err := pocketIDUpload(u)
		if err != nil || m+" "+target != want {
			t.Errorf("%s: %s %s %v", u, m, target, err)
		}
	}
}

func TestPocketIDURLs(t *testing.T) {
	d := &Deployer{M: iconManifest("auth.example")}
	for u, want := range map[string]bool{
		"https://auth.example/api/oidc/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=false": true,
		"https://auth.example/api/application-images/logo?light=true":                                 true,
		"https://auth.example/api/application-images/background":                                      true,
		"https://auth.example/api/application-images/other":                                           false,
		"https://auth.example/api/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo?light=true":       true,
		"https://auth.example/api/application-assets/favicon":                                         true,
		"https://auth.example/api/application-assets/font":                                            false,
		"https://auth.example/api/admin/application-assets/logo":                                      false,
		"https://auth.example/api/admin/clients/a50ba880-c3a4-45d4-be5e-ba3ffeee1d21/logo":            false,
		"https://other.example/api/application-images/logo":                                           false,
		"http://auth.example/api/application-images/logo":                                             false,
		"https://auth.example/logo.svg":                                                               false,
	} {
		if got := d.pocketID(u); got != want {
			t.Errorf("%s: %v", u, got)
		}
	}
}
