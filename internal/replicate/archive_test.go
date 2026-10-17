// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type tent struct {
	name, body, link string
	typ              byte
	mode             int64
	mtime            time.Time
}

func mkTar(t *testing.T, ents ...tent) *bytes.Reader {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range ents {
		if e.typ == 0 {
			e.typ = tar.TypeReg
		}
		if e.mode == 0 {
			e.mode = 0o644
			if e.typ == tar.TypeDir {
				e.mode = 0o755
			}
		}
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link, ModTime: e.mtime}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			w.Write([]byte(e.body))
		}
	}
	w.Close()
	return bytes.NewReader(b.Bytes())
}

func TestExtractTarUnpacksADirectoryWithItsFilesLinksAndTimes(t *testing.T) {
	root := t.TempDir()
	at := time.Date(2026, 10, 14, 8, 4, 0, 0, time.UTC)
	got, err := ExtractTar(mkTar(t,
		tent{name: "custom/", typ: tar.TypeDir, mtime: at},
		tent{name: "custom/css/", typ: tar.TypeDir, mtime: at},
		tent{name: "custom/css/a.css", body: "body {}", mtime: at, mode: 0o640},
		tent{name: "custom/images/", typ: tar.TypeDir, mode: 0o555, mtime: at}, // read-only directory with a file in it
		tent{name: "custom/images/logo.png", body: "PNG", mtime: at},
		tent{name: "custom/latest", typ: tar.TypeSymlink, link: "css/a.css", mtime: at},
		tent{name: "custom/null", typ: tar.TypeChar, mtime: at},
	), root, ExtractLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Files != 2 || got.Dirs != 2 || got.Links != 1 || got.Skipped != 1 || got.Bytes != 10 {
		t.Errorf("%+v", got)
	}
	m := walk(t, root)
	if p := paths(m); p != "css,css/a.css,images,images/logo.png,latest" {
		t.Errorf("the first component is removed and the device skipped: %s", p)
	}
	by := map[string]Entry{}
	for _, e := range m.Entries {
		by[e.Path] = e
	}
	if e := by["css/a.css"]; e.Mode != 0o640 || e.SHA256 != sum([]byte("body {}")) || e.MTime != at.UnixNano() {
		t.Errorf("mode, content and time are kept: %+v", e)
	}
	if by["images"].Mode != 0o555 || by["css"].MTime != at.UnixNano() || by["images"].MTime != at.UnixNano() {
		t.Errorf("a directory keeps its mode and its time, set after its children were made: %+v %+v", by["images"], by["css"])
	}
	if by["latest"].Type != "symlink" || by["latest"].Link != "css/a.css" {
		t.Errorf("a link is recorded as a link: %+v", by["latest"])
	}
	os.Chmod(filepath.Join(root, "images"), 0o755) // let the test's cleanup remove it
}

func TestExtractTarRefusesEverythingHostile(t *testing.T) {
	outside := t.TempDir()
	for name, ents := range map[string][]tent{
		"a name that climbs out":               {{name: "custom/../escaped", body: "x"}},
		"a deeper climb":                       {{name: "custom/a/../../escaped", body: "x"}},
		"an absolute name":                     {{name: "/etc/passwd", body: "x"}},
		"an entry outside the directory":       {{name: "other-top-level-file", body: "x"}},
		"parent as the directory":              {{name: "../x/y", body: "x"}},
		"two top-level directories":            {{name: "custom/a", body: "1"}, {name: "other/b", body: "2"}},
		"a dot component":                      {{name: "custom/./a", body: "1"}},
		"a file where the directory should be": {{name: "custom", body: "i am a file"}},
		"a duplicate":                          {{name: "custom/a", body: "1"}, {name: "custom/a", body: "2"}},
		"a hard link":                          {{name: "custom/a", body: "1"}, {name: "custom/b", typ: tar.TypeLink, link: "custom/a"}},
		"a file below a planted link":          {{name: "custom/link", typ: tar.TypeSymlink, link: outside}, {name: "custom/link/pwned", body: "x"}},
		"a file below a planted relative link": {{name: "custom/up", typ: tar.TypeSymlink, link: ".."}, {name: "custom/up/pwned", body: "x"}},
		"a file below a regular file":          {{name: "custom/f", body: "x"}, {name: "custom/f/child", body: "y"}},
	} {
		root := t.TempDir()
		_, err := ExtractTar(mkTar(t, ents...), root, ExtractLimits{})
		if err == nil {
			t.Errorf("%s must be refused", name)
		}
		for _, p := range []string{filepath.Join(filepath.Dir(root), "escaped"), filepath.Join(root, "..", "escaped"), filepath.Join(outside, "pwned"), "/etc/passwd.bak"} {
			if _, err := os.Stat(p); err == nil && !strings.Contains(p, "passwd") {
				t.Errorf("%s: %s was written", name, p)
			}
		}
	}
}

func TestExtractTarBoundsItsSize(t *testing.T) {
	root := t.TempDir()
	if _, err := ExtractTar(mkTar(t, tent{name: "d/a", body: strings.Repeat("x", 600)}, tent{name: "d/b", body: strings.Repeat("y", 600)}), root, ExtractLimits{MaxBytes: 1000}); err == nil {
		t.Error("more bytes than the bound")
	}
	var many []tent
	for i := 0; i < 20; i++ {
		many = append(many, tent{name: "d/f" + string(rune('a'+i)), body: "x"})
	}
	if _, err := ExtractTar(mkTar(t, many...), t.TempDir(), ExtractLimits{MaxEntries: 10}); err == nil {
		t.Error("more entries than the bound")
	}
	if _, err := ExtractTar(mkTar(t, tent{name: "d/a", body: strings.Repeat("x", 1000)}), t.TempDir(), ExtractLimits{MaxBytes: 1000}); err != nil {
		t.Errorf("exactly the bound is fine: %v", err)
	}
	if _, err := ExtractTar(bytes.NewReader([]byte("this is not a tar archive at all, just bytes")), t.TempDir(), ExtractLimits{}); err == nil {
		t.Error("garbage is an error")
	}
	// A tar cut short inside a file.
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	w.WriteHeader(&tar.Header{Name: "d/big", Typeflag: tar.TypeReg, Mode: 0o644, Size: 5000})
	w.Write(bytes.Repeat([]byte("z"), 5000))
	w.Close()
	if _, err := ExtractTar(bytes.NewReader(b.Bytes()[:900]), t.TempDir(), ExtractLimits{}); err == nil {
		t.Error("a truncated archive")
	}
}

func TestStableCopyWaitsForTwoEqualReads(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "copy.db")
	reads := 0
	seq := []string{"half-written", "being written", "settled", "settled"}
	read := func(context.Context) ([]byte, error) { b := []byte(seq[reads]); reads++; return b, nil }
	if err := StableCopy(bg, read, dst, 5, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "settled" || reads != 4 {
		t.Errorf("%q after %d reads: a changing file is read again until two reads agree", b, reads)
	}
	if _, err := os.Stat(dst + ".tmp"); err == nil {
		t.Error("no temporary file is left")
	}
	// A file that never settles is an error and leaves nothing.
	n := 0
	dst2 := filepath.Join(t.TempDir(), "never.db")
	err := StableCopy(bg, func(context.Context) ([]byte, error) { n++; return []byte{byte(n)}, nil }, dst2, 3, time.Millisecond)
	if !errors.Is(err, ErrUnstable) {
		t.Errorf("%v", err)
	}
	if _, err := os.Stat(dst2); err == nil {
		t.Error("an unstable file is not written")
	}
	// A read error stops it at once, and a cancelled context stops the wait.
	if err := StableCopy(bg, func(context.Context) ([]byte, error) { return nil, errors.New("container is gone") }, dst2, 3, time.Millisecond); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Errorf("%v", err)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if err := StableCopy(ctx, func(context.Context) ([]byte, error) { return []byte("x"), nil }, dst2, 3, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

func TestReplaceDirSwapsInAWholeDirectoryOrChangesNothing(t *testing.T) {
	parent := t.TempDir()
	final := filepath.Join(parent, "custom")
	fill := func(content string) func(string) error {
		return func(dir string) error { return os.WriteFile(filepath.Join(dir, "f"), []byte(content), 0o644) }
	}
	if err := ReplaceDir(final, fill("one")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(final, "f")); string(b) != "one" {
		t.Errorf("%q", b)
	}
	if err := ReplaceDir(final, fill("two")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(final, "f")); string(b) != "two" {
		t.Errorf("replaced: %q", b)
	}
	// A failed fill leaves the directory as it was and no debris.
	if err := ReplaceDir(final, func(string) error { return errors.New("the container went away") }); err == nil {
		t.Fatal("the failure is returned")
	}
	if b, _ := os.ReadFile(filepath.Join(final, "f")); string(b) != "two" {
		t.Errorf("a failure changes nothing: %q", b)
	}
	if ents, _ := os.ReadDir(parent); len(ents) != 1 {
		t.Errorf("no .new or .old is left behind: %v", ents)
	}
	// Debris of a crashed earlier run does not get in the way.
	os.MkdirAll(final+".new/stale", 0o755)
	os.MkdirAll(final+".old/stale", 0o755)
	if err := ReplaceDir(final, fill("three")); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(parent); len(ents) != 1 {
		t.Errorf("%v", ents)
	}
}
