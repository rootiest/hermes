// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/trust/trusttest"
)

func TestSignAReleaseAtTheWorkstation(t *testing.T) {
	r := newSignRig(t)
	os.WriteFile(r.manifest, []byte("version: 1\nhosts:\n  h1: {tailnet: 100.64.0.1, role: witness}\nservices: {}\n"), 0o600)
	rel := filepath.Join(r.home, "release.key")
	if code, out, errb := r.run("release", "keygen", "--release-key", rel, "--comment", "ws"); code != 0 || !strings.Contains(out, "release-mldsa87 SHA256:") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if code, _, errb := r.run("release", "keygen", "--release-key", rel); code != 1 || !strings.Contains(errb, "never replaced") {
		t.Errorf("%d %q", code, errb)
	}
	bin := filepath.Join(r.home, "hermes")
	os.WriteFile(bin, []byte("a binary"), 0o755)
	sign := func(args ...string) (int, string, string) {
		return r.run(append(append([]string{"release", "sign", "--key", r.key, "--release-key", rel}, args...), r.manifest)...)
	}
	if code, _, errb := sign("--binary", platform()+"="+bin); code != 1 || !strings.Contains(errb, "needs --version") {
		t.Errorf("%d %q", code, errb)
	}
	if code, out, errb := sign("--version", "v9", "--binary", platform()+"="+bin); code != 0 || !strings.Contains(out, "signed v9 (digest ") || !strings.Contains(out, "and the release key SHA256:") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	// both keys pinned, and a passkey beside them
	ssh, _ := os.ReadFile(r.key + ".pub")
	relPub, _ := os.ReadFile(rel + ".pub")
	pins := filepath.Join(r.home, ".config/hermes/owner.keys")
	os.WriteFile(pins, []byte(string(ssh)+string(relPub)+trusttest.New("hermes.example.org").Public().Line()+"\n"), 0o644)
	if code, out, _ := r.run("release", "keys"); code != 0 || strings.Count(out, "\n") != 3 || !strings.Contains(out, "passkey for hermes.example.org") {
		t.Errorf("%d %q", code, out)
	}
	if code, _, errb := r.run("manifest", "verify", "--binary", bin, r.manifest); code != 0 {
		t.Errorf("%d %q", code, errb)
	}
	if _, note, err := loadManifestNote(r.manifest); err != nil || !strings.Contains(note, "signed by SHA256:") {
		t.Errorf("the daemon: %q %v", note, err)
	}
	os.WriteFile(bin, []byte("another"), 0o755)
	if code, _, errb := r.run("manifest", "verify", "--binary", bin, r.manifest); code != 1 || !strings.Contains(errb, "not the one the release was signed for") {
		t.Errorf("another binary: %d %q", code, errb)
	}
	// the manifest only: it covers no binary
	if code, out, errb := sign(); code != 0 || !strings.Contains(out, "signed manifest-") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if code, _, errb := r.run("manifest", "verify", "--binary", bin, r.manifest); code != 1 || !strings.Contains(errb, "names no binary") {
		t.Errorf("%d %q", code, errb)
	}
	// without the release key a host that pins it takes nothing, in either form
	if code, _, errb := r.run("release", "sign", "--key", r.key, r.manifest); code != 0 {
		t.Fatal(errb)
	}
	if code, _, errb := r.run("manifest", "verify", r.manifest); code != 1 || !strings.Contains(errb, "release key") {
		t.Errorf("%d %q", code, errb)
	}
	r.run("manifest", "sign", "--key", r.key, r.manifest)
	if code, _, errb := r.run("manifest", "verify", r.manifest); code != 1 || !strings.Contains(errb, "release key") {
		t.Errorf("%d %q", code, errb)
	}
}

func TestADeployToApproveIsCheckedHereFirst(t *testing.T) {
	r := newSignRig(t)
	rel := filepath.Join(r.home, "release.key")
	t.Setenv("HERMES_RELEASE_KEY", rel)
	deploy := func(hosts ...string) (int, string, string) {
		return r.run(append([]string{"release", "deploy", "--dry-run", "--manifest", r.manifest}, hosts...)...)
	}
	os.WriteFile(r.manifest, []byte("version: 1\nhosts:\n  h1: {tailnet: 100.64.0.1, role: witness}\nservices: {}\n"), 0o600)
	if code, _, errb := deploy("h1"); code != 1 || !strings.Contains(errb, "no release section") {
		t.Errorf("%d %q", code, errb)
	}
	os.WriteFile(r.manifest, []byte(`version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness}
  h2: {tailnet: 100.64.0.2, role: standalone, platform: haos, heartbeat_port: 8099}
devices:
  desk: {tailnet: 100.64.0.9}
services: {}
release: {site: hermes.example.org, hosts: [h1], from: [desk]}
`), 0o600)
	if code, _, errb := deploy("h1"); code != 1 || !strings.Contains(errb, "hermes release keygen") {
		t.Errorf("%d %q", code, errb)
	}
	r.run("release", "keygen")
	if code, out, errb := deploy("h2", "h1"); code != 0 || !strings.Contains(out, "h2: a Home Assistant OS host needs a deploy from the workstation") || !strings.Contains(out, "to 1 host(s)") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	if code, _, errb := deploy("h2"); code != 1 || !strings.Contains(errb, "no host is left") {
		t.Errorf("%d %q", code, errb)
	}
	if code, _, errb := deploy("zz"); code != 1 || !strings.Contains(errb, "not a host") {
		t.Errorf("%d %q", code, errb)
	}
}

func TestWhatThePageSaysAboutARelease(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.org", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	revs := map[string]string{}
	for _, c := range []string{"one", "two", "three"} {
		git("commit", "-q", "--allow-empty", "-m", c)
		revs[c] = git("rev-parse", "--short", "HEAD")
	}
	got := strings.Join(commitsSince(repo, []string{revs["two"], revs["one"] + "-dirty", "gone99"}), "\n")
	if !strings.Contains(got, " two") || !strings.Contains(got, " three") || strings.Contains(got, " one") || !strings.Contains(got, "gone99, which is not in this repository") {
		t.Errorf("%s", got)
	}
	git("checkout", "-q", revs["one"])
	if got := strings.Join(commitsSince(repo, []string{revs["three"]}), "\n"); !strings.Contains(got, "GOES BACK") {
		t.Errorf("%s", got)
	}
	diff := manifestChanges([]byte("a\nnew\n"))(map[string][]byte{"h1": []byte("a\nold\n"), "h2": []byte("a\nold\n"), "h3": []byte("a\nnew\n")})
	if !strings.HasPrefix(diff, "# on h1, h2\n@@") || !strings.Contains(diff, "-old\n+new") || strings.Contains(diff, "h3") {
		t.Errorf("%s", diff)
	}
	if long := manifestChanges(bytes.Repeat([]byte("x\n"), maxChanges))(map[string][]byte{"h1": nil}); !strings.Contains(long, "CUT HERE") {
		t.Error("a long diff says it was cut")
	}
}

// The daemon of a page's host serves the page on its own port and the release endpoints on the API, for the named devices only.
func TestTheDaemonServesTheApprovalPage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	mf := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(mf, fmt.Appendf(nil, `version: 1
hosts:
  alpha: {tailnet: 127.0.0.1, role: witness}
devices:
  desk: {tailnet: 100.64.0.9}
services: {}
release: {site: hermes.example.org, hosts: [alpha], port: %d, from: [desk]}
`, port), 0o600)
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() {
		done <- runDaemon(ctx, runOptions{manifest: mf, host: "alpha", docker: filepath.Join(t.TempDir(), "none.sock"), listen: "127.0.0.1:0", interval: time.Hour}, ready)
	}()
	defer func() { cancel(); <-done }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	resp, err := http.Post("http://"+addr+"/v1/release/stage", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a release from a host's address: %d", resp.StatusCode)
	}
	ask := func(host string) (int, error) {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/passkey", port), nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}
	code, err := ask("hermes.example.org")
	for i := 0; err != nil && i < 50; i++ {
		time.Sleep(20 * time.Millisecond)
		code, err = ask("hermes.example.org")
	}
	if err != nil || code != http.StatusOK {
		t.Errorf("the page: %d %v", code, err)
	}
	if code, _ := ask("127.0.0.1"); code == http.StatusOK {
		t.Error("the page answers under another name")
	}
}

func TestAPlatformIsNamedOnce(t *testing.T) {
	if _, err := binaries([]string{"linux/amd64=a", "linux/arm64=b"}); err != nil {
		t.Error(err)
	}
	if _, err := binaries([]string{"linux/amd64=a", "linux/amd64=b"}); err == nil {
		t.Error("the second binary would replace the first")
	}
}
