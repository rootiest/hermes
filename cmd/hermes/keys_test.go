// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"crypto/ed25519"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestKeysInitAndShow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.key")
	var out, errb bytes.Buffer
	if code := run([]string{"keys", "init", "--key", path}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "ed25519:") || !strings.Contains(out.String(), "fingerprint ") {
		t.Fatalf("%d %q %q", code, out.String(), errb.String())
	}
	first := strings.SplitN(out.String(), "\n", 2)[0]
	out.Reset()
	if code := run([]string{"keys", "init", "--key", path}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "never replaced") {
		t.Errorf("init twice: %d %q", code, errb.String())
	}
	out.Reset()
	if code := run([]string{"keys", "show", "--key", path}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), first+"\n") {
		t.Errorf("show: %d %q", code, out.String())
	}
	if code := run([]string{"keys", "show", "--key", path + ".nope"}, &out, &errb); code != 1 {
		t.Errorf("no key: %d", code)
	}
	if code := run([]string{"keys", "rotate"}, &out, &errb); code != 2 {
		t.Errorf("unknown: %d", code)
	}
}

func TestHostSignerSignsAsThisHostAndSaysWhenTheManifestDisagrees(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.key")
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {}}}
	if loadHostKey(m, "h1", path) != nil {
		t.Error("no key, no signer")
	}
	k, err := hostkey.Generate(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded := loadHostKey(m, "h1", path)
	if loaded == nil || loaded.Public() != k.Public() {
		t.Fatal("the key")
	}
	sign := hostSigner(loaded, "h1")
	req := httptest.NewRequest("POST", "/v1/notify", nil)
	if err := sign(req, []byte("b"), "h2"); err != nil || !strings.HasPrefix(req.Header.Get(hostkey.Header), "host=h1;") {
		t.Errorf("%v %q", err, req.Header.Get(hostkey.Header))
	}
	pub, _ := hostkey.ParsePublic(k.Public())
	v := &hostkey.Verifier{Self: "h2", Keys: func(string) []ed25519.PublicKey { return []ed25519.PublicKey{pub} }}
	if err := v.Verify(req, []byte("b"), "h1"); err != nil {
		t.Errorf("what it signs verifies with its key: %v", err)
	}
}
