// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateArchivesCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var out, errb bytes.Buffer
	if code := updateArchives(nil, &out, &errb); code != 0 || !strings.Contains(out.String(), "no update archives") {
		t.Fatalf("empty: %d %q %q", code, out.String(), errb.String())
	}

	dir := filepath.Join(home, ".hermes-update", "c")
	os.MkdirAll(dir, 0o700)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	tw.WriteHeader(&tar.Header{Name: "gitea/data/gitea.db", Mode: 0o600, Size: 3})
	tw.Write([]byte("abc"))
	tw.Close()
	zw.Close()
	os.WriteFile(filepath.Join(dir, "update-c-gitea-20261125T041033.tgz"), buf.Bytes(), 0o600)
	os.WriteFile(filepath.Join(dir, "update-c-gitea-20261125T041033-compose.yaml"), []byte("services: {}\n"), 0o600)

	out.Reset()
	errb.Reset()
	if code := updateArchives([]string{"--verify"}, &out, &errb); code != 0 {
		t.Fatalf("verify: %d %q", code, errb.String())
	}
	for _, want := range []string{"update-c-gitea-20261125T041033", "2026-11-25 04:10", "ok (1 entries, 3 B unpacked)", "1 update(s)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if code := updateArchives([]string{"--json", "c"}, &out, &errb); code != 0 {
		t.Fatalf("json: %d", code)
	}
	var as []map[string]any
	if err := json.Unmarshal(out.Bytes(), &as); err != nil || len(as) != 1 || as[0]["dir"] != "c" {
		t.Errorf("json: %v %s", err, out.String())
	}

	os.WriteFile(filepath.Join(dir, "update-c-gitea-20261101T010101.tgz"), buf.Bytes()[:10], 0o600)
	out.Reset()
	errb.Reset()
	if code := updateArchives([]string{"--verify"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "1 archive(s) failed") {
		t.Errorf("broken archive: %d %q", code, errb.String())
	}
	if code := updateArchives([]string{"../x"}, &out, &errb); code != 1 {
		t.Errorf("path as group: %d", code)
	}
}

// `hermes failover archives` lists what failbacks left, in their own folder, and names a broken one with --verify.
func TestFailoverArchivesCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var out, errb bytes.Buffer
	if code := runFailover([]string{"archives"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "no failback archives in "+home) {
		t.Fatalf("empty: %d %q %q", code, out.String(), errb.String())
	}
	dir := filepath.Join(home, ".hermes-failback", "c")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "before-c-receive-c-failback-20261026T130456-3b886d.tgz"), []byte("not gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := runFailover([]string{"archives", "c"}, &out, &errb); code != 0 {
		t.Fatalf("list: %d %q", code, errb.String())
	}
	for _, want := range []string{"c-receive-c-failback-20261026T130456-3b886d", "2026-10-26 13:04", "1 failback(s), 8 B in "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	errb.Reset()
	if code := runFailover([]string{"archives", "--verify"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "1 archive(s) failed") {
		t.Errorf("broken archive: %d %q", code, errb.String())
	}
}
