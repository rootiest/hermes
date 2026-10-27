// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/icons"
)

func TestIconsDeploy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/icons/color/rootiest-vault.svg" {
			w.Write([]byte("<svg>new</svg>"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	old := newIconFetcher
	newIconFetcher = func() *icons.Fetcher { return &icons.Fetcher{PagesURL: srv.URL + "/icons/", APIURL: srv.URL + "/api"} }
	defer func() { newIconFetcher = old }()

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	mp := filepath.Join(dir, "manifest.yaml")
	os.WriteFile(mp, []byte(iconsManifest), 0o644)
	os.MkdirAll(filepath.Join(dir, "vault"), 0o755)
	os.WriteFile(filepath.Join(dir, "vault/logo.svg"), []byte("<svg>old</svg>"), 0o644)
	deploy := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"icons", "deploy", "--manifest", mp, "--host", "a", "--state", filepath.Join(dir, "state.db")}, args...), &out, &errb)
		return code, out.String(), errb.String()
	}
	code, out, errb := deploy("vault")
	if code != 0 || !strings.Contains(out, "would replace") || !strings.Contains(out, "plan only") {
		t.Errorf("plan: %d %s %s", code, out, errb)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "vault/logo.svg")); string(b) != "<svg>old</svg>" {
		t.Error("the plan wrote")
	}
	code, out, errb = deploy("vault", "--apply")
	if code != 0 || !strings.Contains(out, "replaced") || !strings.Contains(out, filepath.Join(dir, ".local/share/hermes/icon-backups")) {
		t.Errorf("apply: %d %s %s", code, out, errb)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "vault/logo.svg")); string(b) != "<svg>new</svg>" {
		t.Errorf("not deployed: %q", b)
	}
	if code, out, _ = deploy("vault"); code != 0 || !strings.Contains(out, "current") {
		t.Errorf("after: %d %s", code, out)
	}
	if code, _, _ = deploy("vault", "--force"); code != 2 {
		t.Errorf("--force without --apply is a usage error: %d", code)
	}
	if code, _, _ = deploy("nope"); code != 1 {
		t.Errorf("an unknown service: %d", code)
	}
}
