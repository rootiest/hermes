// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// signRig is a home with a manifest and an SSH key that signs it.
type signRig struct {
	t                   *testing.T
	home, manifest, key string
}

func newSignRig(t *testing.T) *signRig {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	r := &signRig{t: t, home: t.TempDir()}
	t.Setenv("HOME", r.home)
	os.MkdirAll(filepath.Join(r.home, ".config/hermes"), 0o700)
	r.manifest = filepath.Join(r.home, ".config/hermes/manifest.yaml")
	os.WriteFile(r.manifest, []byte("version: 1\nhosts:\n  h1: {tailnet: 100.64.0.1, role: worker}\nservices: {}\n"), 0o600)
	r.key = filepath.Join(r.home, "owner")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "owner@test", "-f", r.key).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	return r
}

func (r *signRig) run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func (r *signRig) pin(mode os.FileMode) {
	pub, _ := os.ReadFile(r.key + ".pub")
	p := filepath.Join(r.home, ".config/hermes/owner.keys")
	os.WriteFile(p, pub, 0o600)
	os.Chmod(p, mode)
}

func TestSignAndVerifyAManifest(t *testing.T) {
	r := newSignRig(t)
	code, out, errb := r.run("manifest", "sign", "--key", r.key, r.manifest)
	if code != 0 || !strings.Contains(out, "by SHA256:") || !strings.Contains(out, "owner@test") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	r.pin(0o644)
	if code, out, errb := r.run("manifest", "verify", r.manifest); code != 0 || !strings.HasPrefix(out, "ok: signed by SHA256:") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	// the floor: a manifest signed before the one in use is refused, the same or a later one is not
	cur := filepath.Join(r.home, "current.sig")
	old, _ := os.ReadFile(r.manifest + ".sig")
	later := strings.Replace(string(old), "signed 20", "signed 21", 1) // a century on: only its time is read
	os.WriteFile(cur, []byte(later), 0o644)
	if code, _, errb := r.run("manifest", "verify", "--current", cur, r.manifest); code != 1 || !strings.Contains(errb, "before the manifest in use") {
		t.Errorf("an older manifest: %d %q", code, errb)
	}
	os.WriteFile(cur, old, 0o644)
	if code, _, errb := r.run("manifest", "verify", "--current", cur, r.manifest); code != 0 {
		t.Errorf("the same one again: %d %q", code, errb)
	}
	if code, _, errb := r.run("manifest", "verify", "--current", filepath.Join(r.home, "none.sig"), r.manifest); code != 0 {
		t.Errorf("no manifest in use yet: %d %q", code, errb)
	}
	os.WriteFile(cur, []byte("junk"), 0o644)
	if code, _, _ := r.run("manifest", "verify", "--current", cur, r.manifest); code != 1 {
		t.Error("a signature in use that cannot be read is not ignored")
	}
	// a changed manifest
	os.WriteFile(r.manifest, []byte("version: 1\nhosts:\n  h1: {tailnet: 100.64.0.66, role: worker}\nservices: {}\n"), 0o600)
	if code, _, errb := r.run("manifest", "verify", r.manifest); code != 1 || !strings.Contains(errb, "another manifest") {
		t.Errorf("%d %q", code, errb)
	}
	// verify needs owner keys
	if code, _, errb := r.run("manifest", "verify", "--owner-keys", filepath.Join(r.home, "nope"), r.manifest); code != 1 || !strings.Contains(errb, "owner keys") {
		t.Errorf("%d %q", code, errb)
	}
	t.Setenv("HERMES_SIGN_KEY", "") // the owner's shell may set it
	if code, _, _ := r.run("manifest", "sign", r.manifest); code != 2 {
		t.Error("sign needs a key")
	}
	t.Setenv("HERMES_SIGN_KEY", r.key)
	if code, _, errb := r.run("manifest", "sign", r.manifest); code != 0 {
		t.Errorf("$HERMES_SIGN_KEY: %d %q", code, errb)
	}
}

func TestSigningRefusesAKeyWhosePublicHalfDoesNotMatch(t *testing.T) {
	r := newSignRig(t)
	other := filepath.Join(r.home, "other")
	exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", other).Run()
	pub, _ := os.ReadFile(other + ".pub")
	os.WriteFile(r.key+".pub", pub, 0o644)
	// ssh-keygen refuses it itself; Hermes checks again in case it does not
	if code, _, errb := r.run("manifest", "sign", "--key", r.key, r.manifest); code != 1 || !(strings.Contains(errb, "does not verify") || strings.Contains(errb, "doesn't match")) {
		t.Errorf("%d %q", code, errb)
	}
	if _, err := os.Stat(r.manifest + ".sig"); err == nil {
		t.Error("nothing is written")
	}
}

func TestAHostWithOwnerKeysRunsOnlyASignedManifest(t *testing.T) {
	r := newSignRig(t)
	if _, note, err := loadManifestNote(r.manifest); err != nil || !strings.Contains(note, "not checked") {
		t.Errorf("no owner keys yet: %q %v", note, err)
	}
	r.pin(0o644)
	if _, err := loadManifest(r.manifest); err == nil || !strings.Contains(err.Error(), "there is no signature") {
		t.Errorf("unsigned: %v", err)
	}
	if code, _, errb := r.run("manifest", "sign", "--key", r.key, r.manifest); code != 0 {
		t.Fatal(errb)
	}
	m, note, err := loadManifestNote(r.manifest)
	if err != nil || m.Hosts["h1"].Tailnet != "100.64.0.1" || !strings.Contains(note, "signed by SHA256:") || !strings.Contains(note, time.Now().UTC().Format("2006-01-02")) {
		t.Errorf("%q %v", note, err)
	}
	// an edit on the host after it was signed
	raw, _ := os.ReadFile(r.manifest)
	os.WriteFile(r.manifest, append(raw, "# x\n"...), 0o600)
	if _, err := loadManifest(r.manifest); err == nil || !strings.Contains(err.Error(), "another manifest") {
		t.Errorf("edited: %v", err)
	}
	os.WriteFile(r.manifest, raw, 0o600)
	// the commands that act on the manifest refuse it too, not just the daemon
	os.Remove(r.manifest + ".sig")
	if code, _, errb := r.run("notify", "--manifest", r.manifest, "x"); code == 0 || !strings.Contains(errb, "owner signed") {
		t.Errorf("hermes notify: %d %q", code, errb)
	}
	// a pin others could change is an error, never no check
	r.run("manifest", "sign", "--key", r.key, r.manifest)
	r.pin(0o666)
	if _, err := loadManifest(r.manifest); err == nil || !strings.Contains(err.Error(), "owner keys") {
		t.Errorf("%v", err)
	}
}
