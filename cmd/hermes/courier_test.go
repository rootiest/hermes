// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/release"
)

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const courierManifest = `version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness}
  h2: {tailnet: 100.64.0.2, role: standalone, platform: haos, heartbeat_port: 8099}
devices:
  desk: {tailnet: 100.64.0.9}
services: {}
release: {site: hermes.example.org, hosts: [h1], from: [desk], couriers: [h1]}
`

func TestReceiveAnswersACourier(t *testing.T) {
	r := newSignRig(t)
	path := filepath.Join(r.home, ".config", "hermes", "manifest.yaml")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(courierManifest), 0o600)
	os.Remove(defaultOwnerKeys())
	ask := func(host, command string) (int, release.Reply) {
		t.Helper()
		t.Setenv("SSH_ORIGINAL_COMMAND", command)
		code, out, errb := r.run("release", "receive", "--host", host)
		var rep release.Reply
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("%q %q: %v", out, errb, err)
		}
		return code, rep
	}
	if code, rep := ask("h2", "status "+strings.Repeat("0", 32)); code != 0 || rep.State != release.StateNone || rep.Error != "" {
		t.Errorf("%d %+v", code, rep)
	}
	if code, rep := ask("h2", "bash"); code != 1 || rep.Code != 400 {
		t.Errorf("%d %+v", code, rep)
	}
	if code, rep := ask("h1", "install"); code != 1 || !strings.Contains(rep.Error, "no haos host h1") {
		t.Errorf("%d %+v", code, rep)
	}
}

func TestACouriersKey(t *testing.T) {
	r := newSignRig(t)
	dir := filepath.Join(r.home, ".config", "hermes")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(courierManifest), 0o600)
	os.Remove(defaultOwnerKeys())
	os.WriteFile(filepath.Join(dir, "courier.known_hosts"), []byte("100.64.0.2 "+readText(t, r.key+".pub")), 0o600) // no host to ask here
	if code, _, errb := r.run("release", "courier-key", "--host", "h2"); code != 1 || !strings.Contains(errb, "does not name this host") {
		t.Errorf("%d %q", code, errb)
	}
	code, out, errb := r.run("release", "courier-key", "--host", "h1")
	want := `restrict,from="100.64.0.1",command="env HOME=/addon_configs/local_hermes /addon_configs/local_hermes/.local/share/hermes/current/hermes release receive --host h2" ssh-ed25519 `
	if code != 0 || !strings.HasPrefix(out, want) || !strings.HasSuffix(out, "hermes-courier@h1\n") || !strings.Contains(errb, "SHA256:") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if fi, err := os.Stat(filepath.Join(dir, "courier.key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", fi, err)
	}
	if _, again, _ := r.run("release", "courier-key", "--host", "h1"); again != out {
		t.Errorf("a second run made another key: %q", again)
	}
}
