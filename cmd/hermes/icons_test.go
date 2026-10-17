// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/icons"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const iconsManifest = `version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness}
services:
  vault:
    compose: docker/vault
    home: a
    logo: rootiest-vault
    icon_targets:
      - {source: color/rootiest-vault.svg, verify: {file: vault/logo.svg}}
  files:
    compose: docker/files
    home: a
    logo: rootiest-files
    icon_targets:
      - {source: color/rootiest-files.svg, record: true}
  gists:
    compose: docker/gists
    home: a
    logo: rootiest-gists
`

func iconsEnv(t *testing.T) (manifestPath, statePath, home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	manifestPath = filepath.Join(dir, "m.yaml")
	if err := os.WriteFile(manifestPath, []byte(iconsManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return manifestPath, filepath.Join(dir, "state.db"), home
}

func putUpstream(t *testing.T, statePath, source, body, commit string) {
	t.Helper()
	db, err := state.Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SetUpstream(t.Context(), state.Upstream{Source: source, SHA256: icons.Sum([]byte(body)), Commit: commit, CommitDate: time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC), CommitMsg: "feat: change", FetchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestIconsStatusCommand(t *testing.T) {
	mf, sp, home := iconsEnv(t)
	os.MkdirAll(filepath.Join(home, "vault"), 0o755)
	os.WriteFile(filepath.Join(home, "vault", "logo.svg"), []byte("v1"), 0o644)
	args := []string{"icons", "status", "--manifest", mf, "--host", "a", "--state", sp, "--docker", filepath.Join(home, "no.sock")}

	// Nothing fetched: pending, no warning, so exit 0; the untracked service is only info.
	var out, errb bytes.Buffer
	if code := run(args, &out, &errb); code != 0 || !strings.Contains(out.String(), "pending") || !strings.Contains(out.String(), "untracked: gists") {
		t.Fatalf("pending: code %d out %q err %q", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "unrecorded") {
		t.Errorf("the record target has no record: %q", out.String())
	}

	// Current.
	putUpstream(t, sp, "color/rootiest-vault.svg", "v1", "aaaa1111bbbb")
	out.Reset()
	if code := run(args, &out, &errb); code != 0 || !strings.Contains(out.String(), "current") {
		t.Errorf("current: code %d out %q", code, out.String())
	}

	// Upstream moved on: a warning, so exit 1, and the output says since which commit.
	putUpstream(t, sp, "color/rootiest-vault.svg", "v2", "4f1c2d8e9999")
	out.Reset()
	if code := run(args, &out, &errb); code != 1 || !strings.Contains(out.String(), "stale") || !strings.Contains(out.String(), "4f1c2d8e") {
		t.Errorf("stale: code %d out %q", code, out.String())
	}

	// JSON.
	out.Reset()
	run(append(args, "--json"), &out, &errb)
	var rep icons.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Host != "a" || len(rep.Targets) != 2 {
		t.Errorf("json: %v %s", err, out.String())
	}
	if code := run([]string{"icons", "status", "--manifest", mf, "--host", "nope", "--state", sp}, &out, &errb); code != 1 {
		t.Errorf("an unknown host: %d", code)
	}
	if code := run(append(args, "extra"), &out, &errb); code != 2 {
		t.Errorf("a stray argument is a usage error: %d", code)
	}
}

func TestIconsRefreshCommand(t *testing.T) {
	mf, sp, home := iconsEnv(t)
	good := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/icons/color/rootiest-vault.svg"):
			if !good {
				http.Error(w, "down", http.StatusBadGateway)
				return
			}
			w.Write([]byte("vault-bytes"))
		case strings.HasPrefix(r.URL.Path, "/icons/color/rootiest-files.svg"):
			http.NotFound(w, r)
		case r.URL.Path == "/api/commits":
			w.Write([]byte(`[{"sha":"deadbeef0000","commit":{"message":"feat: x\n\nbody","committer":{"date":"2026-10-14T00:00:00Z"}}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := newIconFetcher
	newIconFetcher = func() *icons.Fetcher { return &icons.Fetcher{PagesURL: srv.URL + "/icons/", APIURL: srv.URL + "/api"} }
	defer func() { newIconFetcher = old }()
	args := []string{"icons", "refresh", "--manifest", mf, "--host", "a", "--state", sp, "--docker", filepath.Join(home, "no.sock")}

	putUpstream(t, sp, "color/rootiest-elsewhere.svg", "x", "c") // another host's file in the cache is not listed
	var out, errb bytes.Buffer
	if code := run(args, &out, &errb); code != 0 {
		t.Fatalf("code %d out %q err %q", code, out.String(), errb.String())
	}
	if strings.Contains(out.String(), "elsewhere") {
		t.Errorf("only this host's files are listed:\n%s", out.String())
	}
	for _, want := range []string{"ok       color/rootiest-vault.svg  deadbeef  feat: x", "MISSING  color/rootiest-files.svg", "2 files for a"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	db, _ := state.Open(sp)
	u, _ := db.Upstream(t.Context(), "color/rootiest-vault.svg")
	db.Close()
	if u == nil || u.SHA256 != icons.Sum([]byte("vault-bytes")) {
		t.Errorf("cached: %+v", u)
	}
	// The server breaks: exit 1, the cache is kept.
	good = false
	out.Reset()
	if code := run(args, &out, &errb); code != 1 || !strings.Contains(out.String(), "ERROR    color/rootiest-vault.svg") || !strings.Contains(out.String(), "cache kept") {
		t.Errorf("an outage: code %d out %q", code, out.String())
	}
	db, _ = state.Open(sp)
	u, _ = db.Upstream(t.Context(), "color/rootiest-vault.svg")
	db.Close()
	if u == nil || u.SHA256 != icons.Sum([]byte("vault-bytes")) {
		t.Errorf("the cache survives an outage: %+v", u)
	}
}
