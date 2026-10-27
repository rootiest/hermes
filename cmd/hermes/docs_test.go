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

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const docsManifest = `
version: 1
hosts:
  alpha: {nickname: Alpha, tailnet: 100.64.0.1, role: worker}
  beta:  {nickname: Beta, tailnet: 100.64.0.2, role: witness}
services:
  web: {compose: docker/web, home: alpha}
`

// docsEnv is a manifest file and a fleet view served for each host; down lists the hosts whose API fails.
func docsEnv(t *testing.T, down ...string) (manifestPath string, asked *[]string) {
	t.Helper()
	dir := t.TempDir()
	manifestPath = filepath.Join(dir, "manifest.yaml")
	if err := os.WriteFile(manifestPath, []byte(docsManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	sha := fileSHA256(manifestPath)
	signed := time.Date(2026, 10, 27, 17, 0, 0, 0, time.UTC)
	entry := func(name string, svcs ...catalog.Service) api.HostEntry {
		return api.HostEntry{Name: name, View: &catalog.View{Snapshot: &catalog.Snapshot{
			Host:     catalog.HostFacts{Name: name, CPUs: 2, MemTotalMB: 2048, DiskTotalGB: 40, Hermes: "abc", ManifestSigned: &signed, ManifestSHA256: sha},
			Services: svcs,
		}}}
	}
	fleet := []api.HostEntry{
		entry("alpha", catalog.Service{ID: "web", Declared: true, Compose: true, Containers: []catalog.Container{{Name: "web", Image: "web:1", Restart: "always"}}}),
		entry("beta"),
	}
	asked = &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := strings.TrimPrefix(r.URL.Path, "/")
		*asked = append(*asked, h)
		for _, d := range down {
			if d == h {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"hosts": fleet})
	}))
	t.Cleanup(srv.Close)
	old := fleetURL
	fleetURL = func(h manifest.Host) string {
		for name, ip := range map[string]string{"alpha": "100.64.0.1", "beta": "100.64.0.2"} {
			if h.Tailnet == ip {
				return srv.URL + "/" + name
			}
		}
		return srv.URL + "/unknown"
	}
	t.Cleanup(func() { fleetURL = old })
	return manifestPath, asked
}

func TestDocsWritesThenChecks(t *testing.T) {
	mf, asked := docsEnv(t)
	out := filepath.Join(t.TempDir(), "generated")
	var stdout, stderr bytes.Buffer
	if rc := run([]string{"docs", "--manifest", mf, "--out", out}, &stdout, &stderr); rc != 0 {
		t.Fatalf("rc = %d, stderr: %s", rc, stderr.String())
	}
	if strings.Count(stdout.String(), "wrote ") != 3 {
		t.Errorf("stdout = %q, want three files written", stdout.String())
	}
	if (*asked)[0] != "beta" {
		t.Errorf("asked %v first, want the witness", *asked)
	}
	svc, err := os.ReadFile(filepath.Join(out, "services.md"))
	if err != nil || !strings.Contains(string(svc), "| Alpha | owner | `docker/web` | `web` | `web:1` | always |") {
		t.Errorf("services.md = %q, %v", svc, err)
	}

	stdout.Reset()
	if rc := run([]string{"docs", "--manifest", mf, "--out", out}, &stdout, &stderr); rc != 0 || strings.Count(stdout.String(), "unchanged ") != 3 {
		t.Errorf("second run: rc %d, stdout %q", rc, stdout.String())
	}

	stdout.Reset()
	if rc := run([]string{"docs", "--manifest", mf, "--out", out, "--check"}, &stdout, &stderr); rc != 0 || strings.Count(stdout.String(), "current ") != 3 {
		t.Errorf("check of current files: rc %d, stdout %q", rc, stdout.String())
	}

	if err := os.WriteFile(filepath.Join(out, "hosts.md"), []byte("edited by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(out, "containers.md"))
	stdout.Reset()
	rc := run([]string{"docs", "--manifest", mf, "--out", out, "--check"}, &stdout, &stderr)
	if rc != 1 || !strings.Contains(stdout.String(), "stale "+filepath.Join(out, "hosts.md")) ||
		!strings.Contains(stdout.String(), "missing "+filepath.Join(out, "containers.md")) {
		t.Errorf("check after an edit: rc %d, stdout %q", rc, stdout.String())
	}
	if b, _ := os.ReadFile(filepath.Join(out, "hosts.md")); string(b) != "edited by hand\n" {
		t.Error("--check wrote a file")
	}
}

func TestDocsFallsBackToTheNextHost(t *testing.T) {
	mf, asked := docsEnv(t, "beta")
	out := t.TempDir()
	var stdout, stderr bytes.Buffer
	if rc := run([]string{"docs", "--manifest", mf, "--out", out}, &stdout, &stderr); rc != 0 {
		t.Fatalf("rc = %d, stderr: %s", rc, stderr.String())
	}
	if strings.Join(*asked, ",") != "beta,alpha" || !strings.Contains(stderr.String(), "note: beta: answered 503") {
		t.Errorf("asked %v, stderr %q", *asked, stderr.String())
	}
}

func TestDocsNoHostAnswers(t *testing.T) {
	mf, _ := docsEnv(t, "alpha", "beta")
	out := filepath.Join(t.TempDir(), "generated")
	var stdout, stderr bytes.Buffer
	if rc := run([]string{"docs", "--manifest", mf, "--out", out}, &stdout, &stderr); rc != 1 || !strings.Contains(stderr.String(), "no host gave its fleet view") {
		t.Errorf("rc %d, stderr %q", rc, stderr.String())
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("the output directory was made though nothing was written")
	}
}

func TestDocsFromUnknownHost(t *testing.T) {
	mf, _ := docsEnv(t)
	var stdout, stderr bytes.Buffer
	if rc := run([]string{"docs", "--manifest", mf, "--out", t.TempDir(), "--from", "nope"}, &stdout, &stderr); rc != 2 {
		t.Errorf("rc = %d, want 2", rc)
	}
}

func TestDocsRefusesAnotherManifest(t *testing.T) {
	mf, _ := docsEnv(t)
	if err := os.WriteFile(mf, []byte(docsManifest+"# a local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if rc := run([]string{"docs", "--manifest", mf, "--out", t.TempDir()}, &stdout, &stderr); rc != 1 || !strings.Contains(stderr.String(), "is not the one the hosts run") {
		t.Errorf("rc %d, stderr %q", rc, stderr.String())
	}
}
