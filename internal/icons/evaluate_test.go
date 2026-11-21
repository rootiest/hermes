// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type evalEnv struct {
	home string
	db   *state.DB
	dock *dockeract.Fake
	web  map[string]string // path -> body served by the "service"
}

func newEval(t *testing.T, yaml string) (*Evaluator, *evalEnv) {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(yaml))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	env := &evalEnv{home: t.TempDir(), db: db, web: map[string]string{}, dock: &dockeract.Fake{
		ContainerList: []dockeract.Container{{ID: "c1", Name: "kutt"}}, Files: map[string][]byte{},
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := env.web[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(b))
	}))
	t.Cleanup(srv.Close)
	// the manifest points at example.test; tests rewrite it to the local server
	for _, s := range m.Services {
		for i := range s.IconTargets {
			if v := s.IconTargets[i].Verify; v != nil && v.URL != "" {
				v.URL = srv.URL + strings.TrimPrefix(v.URL, "https://svc.test")
			}
		}
	}
	return &Evaluator{M: m, Self: "a", State: db, Read: Reader{Home: env.home, Docker: env.dock}}, env
}

func (env *evalEnv) put(t *testing.T, rel, body string) {
	t.Helper()
	p := filepath.Join(env.home, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (env *evalEnv) upstream(t *testing.T, source, body, commit, msg string) {
	t.Helper()
	if err := env.db.SetUpstream(bg, state.Upstream{Source: source, SHA256: Sum([]byte(body)), Commit: commit, CommitDate: time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC), CommitMsg: msg, FetchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

const evalYAML = `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: worker, edge: true}
  b: {tailnet: 100.64.0.2, role: witness}
services:
  vault:
    compose: docker/vault
    home: a
    logo: rootiest-vault
    icon_targets:
      - {source: color/rootiest-vault.svg, verify: {file: docker/caddy/static/vault/logo.svg}}
  links:
    compose: docker/kutt
    home: a
    logo: rootiest-links
    icon_targets:
      - {source: color/raster/rootiest-links/favicon.ico, verify: {container: kutt, path: /kutt/custom/images/favicon.ico}}
  notes:
    compose: docker/memos
    home: a
    logo: rootiest-notes
    icon_targets:
      - {source: color/raster/rootiest-notes/apple-touch-icon.png, verify: {url: "https://svc.test/apple-touch-icon.png"}}
  files:
    compose: docker/sftpgo
    home: a
    logo: rootiest-files
    icon_targets:
      - {source: color/rootiest-files.svg, record: true, note: set in the UI}
  gists:
    compose: docker/gists
    home: a
    logo: rootiest-gists
  silent:
    compose: docker/silent
    home: a
    logo: rootiest-silent
    icons_untracked: set from the UI, nothing serves it
  nologo:
    compose: docker/nologo
    home: a
    logo: none
  elsewhere:
    compose: docker/elsewhere
    home: b
    logo: rootiest-else
    icon_targets:
      - {source: color/rootiest-else.svg, record: true}
`

func byService(rep *Report) map[string]TargetStatus {
	out := map[string]TargetStatus{}
	for _, t := range rep.Targets {
		out[t.Service] = t
	}
	return out
}

func codes(rep *Report, service string) []string {
	var out []string
	for _, f := range rep.Findings {
		if f.Service == service {
			out = append(out, f.Severity+":"+f.Code)
		}
	}
	return out
}

func TestNothingIsSaidBeforeUpstreamHasBeenFetched(t *testing.T) {
	e, env := newEval(t, evalYAML)
	env.put(t, "docker/caddy/static/vault/logo.svg", "<svg>old</svg>")
	rep, err := e.Evaluate(bg)
	if err != nil {
		t.Fatal(err)
	}
	if st := byService(rep)["vault"]; st.State != StatePending || st.Deployed != Sum([]byte("<svg>old</svg>")) {
		t.Errorf("pending, but the deployed hash is known: %+v", st)
	}
	for _, f := range rep.Findings {
		if f.Code == CodeStale {
			t.Errorf("no staleness without an upstream to compare with: %+v", f)
		}
	}
}

func TestAVerifiedFileIsCurrentOrStale(t *testing.T) {
	e, env := newEval(t, evalYAML)
	env.put(t, "docker/caddy/static/vault/logo.svg", "<svg>v1</svg>")
	env.upstream(t, "color/rootiest-vault.svg", "<svg>v1</svg>", "aaaa1111bbbb", "feat: vault emblem")
	rep, _ := e.Evaluate(bg)
	if st := byService(rep)["vault"]; st.State != StateCurrent || st.Way != "file" || st.Upstream != st.Deployed {
		t.Errorf("current: %+v", st)
	}
	if got := codes(rep, "vault"); len(got) != 0 {
		t.Errorf("no finding for a current icon: %v", got)
	}
	// Upstream moves on.
	env.upstream(t, "color/rootiest-vault.svg", "<svg>v2</svg>", "4f1c2d8e9999", "feat: shield")
	rep, _ = e.Evaluate(bg)
	st := byService(rep)["vault"]
	if st.State != StateStale {
		t.Fatalf("stale: %+v", st)
	}
	var msg string
	for _, f := range rep.Findings {
		if f.Service == "vault" {
			if f.Severity != "warn" || f.Code != CodeStale {
				t.Errorf("finding: %+v", f)
			}
			msg = f.Message
		}
	}
	for _, want := range []string{"color/rootiest-vault.svg", "vault", "docker/caddy/static/vault/logo.svg", " on a ", "4f1c2d8e", "2026-10-14", "feat: shield"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "4f1c2d8e9") {
		t.Errorf("the commit is shortened to 8: %q", msg)
	}
	// Without the commit (Gitea was unreachable) it still says it differs.
	env.db.SetUpstream(bg, state.Upstream{Source: "color/rootiest-vault.svg", SHA256: Sum([]byte("<svg>v2</svg>")), FetchedAt: time.Now()})
	rep, _ = e.Evaluate(bg)
	if got := codes2(rep, "vault"); got != "warn:"+CodeStale || !strings.Contains(findingFor(rep, "vault"), "its upstream file has changed") {
		t.Errorf("stale without a commit: %s %q", got, findingFor(rep, "vault"))
	}
	// The file is replaced: current again.
	env.put(t, "docker/caddy/static/vault/logo.svg", "<svg>v2</svg>")
	rep, _ = e.Evaluate(bg)
	if st := byService(rep)["vault"]; st.State != StateCurrent {
		t.Errorf("replaced: %+v", st)
	}
}

func findingFor(rep *Report, service string) string {
	for _, f := range rep.Findings {
		if f.Service == service {
			return f.Message
		}
	}
	return ""
}

func codes2(rep *Report, service string) string { return strings.Join(codes(rep, service), ",") }

func TestUnreadableTargets(t *testing.T) {
	e, env := newEval(t, evalYAML)
	env.upstream(t, "color/rootiest-vault.svg", "x", "c", "m")
	env.upstream(t, "color/raster/rootiest-links/favicon.ico", "x", "c", "m")
	env.upstream(t, "color/raster/rootiest-notes/apple-touch-icon.png", "x", "c", "m")
	rep, _ := e.Evaluate(bg)
	by := byService(rep)
	for _, svc := range []string{"vault", "links", "notes"} {
		if by[svc].State != StateUnreadable || by[svc].Detail == "" {
			t.Errorf("%s: a file/container/url that is not there is unreadable: %+v", svc, by[svc])
		}
		if got := codes2(rep, svc); got != "warn:"+CodeUnreadable {
			t.Errorf("%s: %s", svc, got)
		}
	}
	// A directory where a file should be.
	if err := os.MkdirAll(filepath.Join(env.home, "docker/caddy/static/vault/logo.svg"), 0o755); err != nil {
		t.Fatal(err)
	}
	rep, _ = e.Evaluate(bg)
	if st := byService(rep)["vault"]; st.State != StateUnreadable || !strings.Contains(st.Detail, "not a regular file") {
		t.Errorf("a directory: %+v", st)
	}
	// No Docker at all.
	e.Read.Docker = nil
	rep, _ = e.Evaluate(bg)
	if st := byService(rep)["links"]; st.State != StateUnreadable || !strings.Contains(st.Detail, "Docker") {
		t.Errorf("no Docker: %+v", st)
	}
}

func TestContainerAndURLTargets(t *testing.T) {
	e, env := newEval(t, evalYAML)
	env.dock.Files["kutt:/kutt/custom/images/favicon.ico"] = []byte("ico-v1")
	env.web["/apple-touch-icon.png"] = "png-v1"
	env.upstream(t, "color/raster/rootiest-links/favicon.ico", "ico-v1", "c1", "m")
	env.upstream(t, "color/raster/rootiest-notes/apple-touch-icon.png", "png-v2", "c2", "feat: touch")
	rep, _ := e.Evaluate(bg)
	by := byService(rep)
	if by["links"].State != StateCurrent || by["links"].Way != "container" || by["links"].Where != "kutt:/kutt/custom/images/favicon.ico" {
		t.Errorf("container: %+v", by["links"])
	}
	if by["notes"].State != StateStale || by["notes"].Way != "url" {
		t.Errorf("url: %+v", by["notes"])
	}
}

func TestRecordTargets(t *testing.T) {
	e, env := newEval(t, evalYAML)
	env.upstream(t, "color/rootiest-files.svg", "files-v1", "c1", "m")
	rep, _ := e.Evaluate(bg)
	if st := byService(rep)["files"]; st.State != StateUnrecorded || st.Way != "record" || st.Where != "set in the UI" {
		t.Errorf("unrecorded: %+v", st)
	}
	if got := codes2(rep, "files"); got != "info:"+CodeUnrecorded {
		t.Errorf("unrecorded is info: %s", got)
	}
	rec := state.IconRecord{Service: "files", Source: "color/rootiest-files.svg", SHA256: Sum([]byte("files-v1")), SourceCommit: "1111222233334444", DeployedAt: time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)}
	env.db.PutIconRecord(bg, rec)
	rep, _ = e.Evaluate(bg)
	if st := byService(rep)["files"]; st.State != StateCurrent {
		t.Errorf("recorded and current: %+v", st)
	}
	env.upstream(t, "color/rootiest-files.svg", "files-v2", "9999aaaabbbb", "feat: new files icon")
	rep, _ = e.Evaluate(bg)
	st := byService(rep)["files"]
	if st.State != StateStale || !strings.Contains(st.Detail, "11112222") || !strings.Contains(st.Detail, "9999aaaa") {
		t.Errorf("stale record: %+v", st)
	}
	if msg := findingFor(rep, "files"); !strings.Contains(msg, "was deployed from commit 11112222 (2026-10-16)") {
		t.Errorf("message: %q", msg)
	}
	// A record is not an upstream: with nothing fetched, nothing is said, and nothing is claimed unrecorded for a recorded target.
	e2, env2 := newEval(t, evalYAML)
	env2.db.PutIconRecord(bg, rec)
	rep, _ = e2.Evaluate(bg)
	if st := byService(rep)["files"]; st.State != StatePending {
		t.Errorf("recorded, upstream unknown: %+v", st)
	}
}

func TestMissingUpstreamBeatsEverythingElse(t *testing.T) {
	e, env := newEval(t, evalYAML)
	env.put(t, "docker/caddy/static/vault/logo.svg", "whatever")
	env.db.MarkUpstreamMissing(bg, "color/rootiest-vault.svg", time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC))
	env.db.MarkUpstreamMissing(bg, "color/rootiest-files.svg", time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC))
	rep, _ := e.Evaluate(bg)
	if st := byService(rep)["vault"]; st.State != StateMissingUpstream || !strings.Contains(st.Detail, "2026-10-15") {
		t.Errorf("verify: %+v", st)
	}
	if st := byService(rep)["files"]; st.State != StateMissingUpstream {
		t.Errorf("a record target with no record is still missing upstream: %+v", st)
	}
	if got := codes2(rep, "vault"); got != "error:"+CodeMissingUpstream {
		t.Errorf("error severity: %s", got)
	}
}

func TestUntrackedServicesAndWhoseTargetsThese(t *testing.T) {
	e, env := newEval(t, evalYAML)
	_ = env
	rep, _ := e.Evaluate(bg)
	if strings.Join(rep.Untracked, ",") != "gists" {
		t.Errorf("only a service with a logo, no targets and no reason is untracked: %v", rep.Untracked)
	}
	if got := codes2(rep, "gists"); got != "info:"+CodeUntracked {
		t.Errorf("untracked is info: %s", got)
	}
	for _, svc := range []string{"silent", "nologo", "elsewhere"} {
		if got := codes(rep, svc); len(got) != 0 {
			t.Errorf("%s: %v", svc, got)
		}
		if _, ok := byService(rep)[svc]; ok {
			t.Errorf("%s is not this host's to judge", svc)
		}
	}
	// Seen from b, the service homed there is judged, and a's are not.
	e.Self = "b"
	rep, _ = e.Evaluate(bg)
	if len(rep.Targets) != 1 || rep.Targets[0].Service != "elsewhere" || len(rep.Untracked) != 0 {
		t.Errorf("from b: %+v", rep)
	}
}

func TestReadFileMissingURLStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusForbidden) }))
	defer srv.Close()
	if _, err := (Reader{}).Read(bg, manifest.IconVerify{URL: srv.URL + "/x.png"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a non-200 is unreadable: %v", err)
	}
	if _, err := (Reader{}).Read(bg, manifest.IconVerify{}); err == nil {
		t.Error("nothing to read")
	}
}

func TestThemeTargetsAreJudgedButDoNotTrackTheLogo(t *testing.T) {
	y := evalYAML + `  themed:
    compose: docker/themed
    home: a
    logo: rootiest-themed
    icon_targets:
      - {source: themes/themed.css, verify: {file: docker/caddy/static/theme/themed.css}}
  styled:
    compose: docker/styled
    home: a
    logo: rootiest-styled
    icons_untracked: set from the UI, nothing serves it
    icon_targets:
      - {source: themes/styled.css, verify: {file: docker/caddy/static/theme/styled.css}}
`
	e, env := newEval(t, y)
	env.put(t, "docker/caddy/static/theme/themed.css", ":root{}")
	rep, err := e.Evaluate(bg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rep.Untracked, ",") != "gists,themed" {
		t.Errorf("a theme target does not track a service's logo: %v", rep.Untracked)
	}
	if st, ok := byService(rep)["themed"]; !ok || st.Deployed != Sum([]byte(":root{}")) {
		t.Errorf("the theme target is judged like an icon: %+v", st)
	}
	if _, ok := byService(rep)["styled"]; !ok {
		t.Error("a service with icons_untracked still has its theme targets judged")
	}
}
