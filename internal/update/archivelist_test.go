// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTgz(t *testing.T, path string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	zw.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestVerifyTgz(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.tgz")
	b := writeTgz(t, good, map[string]string{"data/app.db": strings.Repeat("x", 5000), "data/conf": "a=b\n"})
	if n, size, err := VerifyTgz(good); err != nil || n != 2 || size != 5004 {
		t.Errorf("good: %d entries, %d bytes, %v", n, size, err)
	}
	cut := filepath.Join(dir, "cut.tgz")
	os.WriteFile(cut, b[:len(b)/2], 0o600)
	if _, _, err := VerifyTgz(cut); err == nil {
		t.Error("a truncated archive passed")
	}
	// Only the gzip trailer's checksum is wrong: every entry reads, the check must still fail.
	crc := filepath.Join(dir, "crc.tgz")
	bad := append([]byte(nil), b...)
	bad[len(bad)-8] ^= 0xff
	os.WriteFile(crc, bad, 0o600)
	if _, _, err := VerifyTgz(crc); err == nil {
		t.Error("an archive with a wrong checksum passed")
	}
	plain := filepath.Join(dir, "plain.tgz")
	os.WriteFile(plain, []byte("not gzip"), 0o600)
	if _, _, err := VerifyTgz(plain); err == nil || !strings.Contains(err.Error(), "not gzip") {
		t.Errorf("plain file: %v", err)
	}
}

// Updates are grouped by plan, newest first in each folder; files not named as an update leaves them are not listed; a missing folder has none.
func TestListArchives(t *testing.T) {
	root := t.TempDir()
	c := filepath.Join(root, "c")
	svc := filepath.Join(root, "services")
	os.MkdirAll(c, 0o700)
	os.MkdirAll(svc, 0o700)
	writeTgz(t, filepath.Join(c, "update-c-gitea-20261125T041033.tgz"), map[string]string{"gitea/data": "x"})
	touch(t, c, "update-c-gitea-20261125T041033-compose.yaml", "update-c-gitea-20261101T010101.tgz", "notes.txt")
	touch(t, svc, "follow-memos-memos-20261120T010101-compose.yaml")

	as, err := ListArchives(root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(as) != 3 {
		t.Fatalf("%d updates: %+v", len(as), as)
	}
	if as[0].Dir != "c" || as[0].Plan != "update-c-gitea-20261125T041033" || as[0].Key != "update-c-gitea" || len(as[0].Files) != 2 {
		t.Errorf("newest: %+v", as[0])
	}
	if as[0].Time.Format("2006-01-02 15:04:05") != "2026-11-25 04:10:33" {
		t.Errorf("time %v", as[0].Time)
	}
	for _, f := range as[0].Files {
		switch {
		case strings.HasSuffix(f.Name, ".tgz"):
			if f.OK == nil || !*f.OK || !strings.HasPrefix(f.Check, "ok (1 entries") {
				t.Errorf("good archive: %+v", f)
			}
			if f.Mode != "0600" {
				t.Errorf("mode %s", f.Mode)
			}
		case f.OK != nil:
			t.Errorf("a compose copy was verified: %+v", f)
		}
	}
	if as[1].Plan != "update-c-gitea-20261101T010101" || as[1].Files[0].OK == nil || *as[1].Files[0].OK {
		t.Errorf("the one-byte archive should fail its check: %+v", as[1])
	}
	if as[2].Dir != "services" || as[2].Key != "follow-memos-memos" {
		t.Errorf("follow: %+v", as[2])
	}

	only, err := ListArchives(root, []string{"services", "missing"}, false)
	if err != nil || len(only) != 1 || only[0].Files[0].OK != nil {
		t.Errorf("limited to services: %+v %v", only, err)
	}
	if _, err := ListArchives(root, []string{"../etc"}, false); err == nil {
		t.Error("a path was taken as a folder")
	}
	if none, err := ListArchives(filepath.Join(root, "absent"), nil, false); err != nil || none != nil {
		t.Errorf("missing root: %+v %v", none, err)
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 6 << 30: "6.0 GiB"} {
		if got := HumanBytes(n); got != want {
			t.Errorf("%d: %s, want %s", n, got, want)
		}
	}
}
