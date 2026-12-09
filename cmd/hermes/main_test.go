// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		code    int
		wantOut string
		wantErr string
	}{
		{"no arguments prints usage and fails", nil, 2, "", "Usage: hermes"},
		{"version", []string{"version"}, 0, "hermes dev", ""},
		{"version flag", []string{"--version"}, 0, "hermes dev", ""},
		{"help", []string{"help"}, 0, "Usage: hermes", ""},
		{"unknown command", []string{"frobnicate"}, 2, "", `unknown command "frobnicate"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if got := run(tc.args, &out, &errb); got != tc.code {
				t.Fatalf("exit code = %d, want %d", got, tc.code)
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("stdout %q does not contain %q", out.String(), tc.wantOut)
			}
			if !strings.Contains(errb.String(), tc.wantErr) {
				t.Errorf("stderr %q does not contain %q", errb.String(), tc.wantErr)
			}
		})
	}
}

func TestManifestCheck(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("version: 1\nhosts: {}\nservices: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		args    []string
		code    int
		wantOut string
		wantErr string
	}{
		{"example is ok", []string{"manifest", "check", "../../docs/examples/manifest.example.yaml"}, 0, "ok: 4 hosts, 4 services", ""},
		{"invalid manifest lists problems", []string{"manifest", "check", bad}, 1, "", "at least one host is required"},
		{"missing file", []string{"manifest", "check", "/nonexistent.yaml"}, 1, "", "no such file"},
		{"bad usage", []string{"manifest"}, 2, "", "usage: hermes manifest check"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if got := run(tc.args, &out, &errb); got != tc.code {
				t.Fatalf("exit code = %d, want %d (stderr %q)", got, tc.code, errb.String())
			}
			if !strings.Contains(out.String(), tc.wantOut) || !strings.Contains(errb.String(), tc.wantErr) {
				t.Errorf("stdout %q / stderr %q, want %q / %q", out.String(), errb.String(), tc.wantOut, tc.wantErr)
			}
		})
	}
}

func TestCatalogAndDriftErrors(t *testing.T) {
	for _, cmd := range []string{"catalog", "drift"} {
		t.Run(cmd+" with an unreachable Docker socket fails cleanly", func(t *testing.T) {
			var out, errb bytes.Buffer
			code := run([]string{cmd, "--docker", filepath.Join(t.TempDir(), "none.sock")}, &out, &errb)
			if code != 1 || !strings.Contains(errb.String(), "docker") {
				t.Fatalf("code %d, stderr %q", code, errb.String())
			}
		})
		t.Run(cmd+" with a bad flag is a usage error", func(t *testing.T) {
			var out, errb bytes.Buffer
			if code := run([]string{cmd, "--nope"}, &out, &errb); code != 2 {
				t.Fatalf("code %d", code)
			}
		})
		t.Run(cmd+" rejects an invalid manifest", func(t *testing.T) {
			bad := filepath.Join(t.TempDir(), "bad.yaml")
			os.WriteFile(bad, []byte("version: 1\nhosts: {}\n"), 0o600)
			var out, errb bytes.Buffer
			code := run([]string{cmd, "--manifest", bad}, &out, &errb)
			if code != 1 || !strings.Contains(errb.String(), "not valid") {
				t.Fatalf("code %d, stderr %q", code, errb.String())
			}
		})
	}
}

func TestIconsCheckCommand(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "icons", "color"), 0o755)
	os.WriteFile(filepath.Join(dir, "icons", "color", "rootiest-status.svg"), []byte("<svg/>"), 0o644)
	mf := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(mf, []byte("version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness}\nservices:\n  s: {compose: docker/s, home: a, logo: rootiest-status}\n  t: {compose: docker/t, home: a, logo: rootiest-gone}\n"), 0o600)
	var out, errb bytes.Buffer
	if code := run([]string{"icons", "check", "--manifest", mf, dir}, &out, &errb); code != 1 || !strings.Contains(out.String(), "MISSING  t: logo is \"rootiest-gone\"") {
		t.Errorf("a missing icon fails the check: code %d out %q err %q", code, out.String(), errb.String())
	}
	out.Reset()
	os.WriteFile(filepath.Join(dir, "icons", "color", "rootiest-gone.svg"), []byte("<svg/>"), 0o644)
	if code := run([]string{"icons", "check", "--manifest", mf, dir}, &out, &errb); code != 0 || !strings.Contains(out.String(), "ok: every declared icon exists") {
		t.Errorf("code %d out %q", code, out.String())
	}
	if code := run([]string{"icons"}, &out, &errb); code != 2 {
		t.Errorf("usage error expected, got %d", code)
	}
}

func TestManifestCheckPrintsNotesForServicesWithoutALogo(t *testing.T) {
	mf := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(mf, []byte("version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness}\nservices:\n  s: {compose: docker/s, home: a}\n"), 0o600)
	var out, errb bytes.Buffer
	if code := run([]string{"manifest", "check", mf}, &out, &errb); code != 0 || !strings.Contains(out.String(), "note: services.s.logo") {
		t.Errorf("code %d out %q", code, out.String())
	}
}

func TestManifestHosts(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"manifest", "hosts", "../../docs/examples/manifest.example.yaml"}, &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	want := "alpha\talpha-vps\t100.64.0.1\tworker\t-\t-\t-\nbeta\tbeta\t100.64.0.2\twitness\t-\t-\t-\ngamma\tgamma\t100.64.0.3\tworker\t-\t-\t-\nhome\thome\t100.64.0.4\tstandalone\t-\t-\t-\n"
	if out.String() != want {
		t.Errorf("hosts:\n%q\nwant\n%q", out.String(), want)
	}
}

func TestManifestHostsShowsTheHeartbeatPort(t *testing.T) {
	mf := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(mf, []byte("version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness, heartbeat_port: 8098}\n  b: {tailnet: 100.64.0.2, role: worker}\n"), 0o600)
	var out, errb bytes.Buffer
	if code := run([]string{"manifest", "hosts", mf}, &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	if want := "a\ta\t100.64.0.1\twitness\t8098\t-\t-\nb\tb\t100.64.0.2\tworker\t-\t-\t-\n"; out.String() != want {
		t.Errorf("hosts:\n%q\nwant\n%q", out.String(), want)
	}
}

func TestManifestHostsFollowsTheDeployOrder(t *testing.T) {
	mf := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(mf, []byte("version: 1\ndeploy_order: [c, a]\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness}\n  b: {tailnet: 100.64.0.2, role: worker}\n  c: {tailnet: 100.64.0.3, role: worker}\n  d: {tailnet: 100.64.0.4, role: worker}\n"), 0o600)
	var out, errb bytes.Buffer
	if code := run([]string{"manifest", "hosts", mf}, &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	want := "c\tc\t100.64.0.3\tworker\t-\t1\t-\na\ta\t100.64.0.1\twitness\t-\t2\t-\nb\tb\t100.64.0.2\tworker\t-\t-\t-\nd\td\t100.64.0.4\tworker\t-\t-\t-\n"
	if out.String() != want {
		t.Errorf("hosts:\n%q\nwant\n%q", out.String(), want)
	}
}

func TestManifestSearchPrefersTheUserConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := defaultManifestPath(); got != "" && got != "/etc/hermes/manifest.yaml" {
		t.Fatalf("unexpected default %q", got)
	}
	cfg := filepath.Join(home, ".config", "hermes")
	os.MkdirAll(cfg, 0o755)
	os.WriteFile(filepath.Join(cfg, "manifest.yaml"), []byte("x"), 0o644)
	if got := defaultManifestPath(); got != filepath.Join(cfg, "manifest.yaml") {
		t.Errorf("default = %q, want the user config", got)
	}
}
