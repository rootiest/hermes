// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type treeEnv struct {
	o    *Owner
	root string
	now  *time.Time
}

func newTreeOwner(t *testing.T) *treeEnv {
	t.Helper()
	root := t.TempDir()
	write(t, root, "keep/a.txt", "alpha")
	write(t, root, "repos/x/HEAD", "ref: main")
	write(t, root, "queues/q", "excluded")
	write(t, root, "big.tar.gz", "excluded too")
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	o := &Owner{Services: []OwnerService{{Name: "svc", To: []string{"heracles"},
		Trees: []TreeSubject{{Name: "data", Root: root, Excludes: []string{"queues", "*.tar.gz"}}}}},
		Out: t.TempDir(), Now: func() time.Time { return now }}
	if err := o.Start(); err != nil {
		t.Fatal(err)
	}
	return &treeEnv{o: o, root: root, now: &now}
}

func TestTheOwnerDescribesATreeAndReusesItBriefly(t *testing.T) {
	e := newTreeOwner(t)
	m, err := e.o.Tree(bg, "svc", "data")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(m.Manifest); got != "keep,keep/a.txt,repos,repos/x,repos/x/HEAD" {
		t.Errorf("the excludes apply: %s", got)
	}
	for _, en := range m.Manifest.Entries {
		if en.Path == "keep/a.txt" && (en.SHA256 != sum([]byte("alpha")) || en.Size != 5) {
			t.Errorf("hashed: %+v", en)
		}
	}
	if m.Service != "svc" || m.Name != "data" || !m.TakenAt.Equal(*e.now) {
		t.Errorf("%+v", m)
	}
	// A change is not seen within the TTL (several fallbacks share one walk) and is after it.
	write(t, e.root, "keep/b.txt", "beta")
	if again, _ := e.o.Tree(bg, "svc", "data"); len(again.Manifest.Entries) != len(m.Manifest.Entries) {
		t.Error("within the TTL the walk is reused")
	}
	*e.now = e.now.Add(treeTTL + time.Second)
	if later, _ := e.o.Tree(bg, "svc", "data"); paths(later.Manifest) != "keep,keep/a.txt,keep/b.txt,repos,repos/x,repos/x/HEAD" {
		t.Errorf("after the TTL: %s", paths(later.Manifest))
	}
	// A file that is gone leaves the cache.
	os.Remove(filepath.Join(e.root, "keep/a.txt"))
	*e.now = e.now.Add(treeTTL + time.Second)
	e.o.Tree(bg, "svc", "data")
	_, st, _ := e.o.tree("svc", "data")
	if _, ok := st.cache["keep/a.txt"]; ok {
		t.Error("the cache does not keep files that are gone")
	}
	if _, err := e.o.Tree(bg, "svc", "nope"); err == nil {
		t.Error("an unknown tree")
	}
	if _, err := e.o.Tree(bg, "nope", "data"); err == nil {
		t.Error("an unknown service")
	}
}

func TestOnlyAFileInTheLastManifestCanBeFetched(t *testing.T) {
	e := newTreeOwner(t)
	if _, _, err := e.o.OpenTreeFile("svc", "data", "keep/a.txt"); err == nil {
		t.Error("nothing can be fetched before a manifest has been served")
	}
	e.o.Tree(bg, "svc", "data")
	f, en, err := e.o.OpenTreeFile("svc", "data", "keep/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "alpha" || en.SHA256 != sum([]byte("alpha")) {
		t.Errorf("%q %+v", b, en)
	}
	write(t, e.root, "keep/new.txt", "added after the manifest")
	for name, rel := range map[string]string{
		"a file the manifest does not list": "keep/new.txt", "an excluded directory": "queues/q", "an excluded pattern": "big.tar.gz",
		"a directory": "keep", "traversal": "../outside.txt", "traversal inside": "keep/../../outside.txt", "an absolute path": "/etc/passwd", "empty": "",
		"a dot": ".", "something never there": "keep/ghost",
	} {
		if f, _, err := e.o.OpenTreeFile("svc", "data", rel); err == nil {
			f.Close()
			t.Errorf("%s (%q) must be refused", name, rel)
		}
	}
	if f, _, err := e.o.OpenTreeFile("svc", "other", "keep/a.txt"); err == nil {
		f.Close()
		t.Error("an unknown tree")
	}
}

func TestASymlinkSwappedInAfterTheWalkLeadsNowhere(t *testing.T) {
	e := newTreeOwner(t)
	outside := t.TempDir()
	write(t, outside, "secret.txt", "not in the tree")
	if err := os.Symlink("keep/a.txt", filepath.Join(e.root, "link")); err != nil {
		t.Fatal(err)
	}
	e.o.Tree(bg, "svc", "data")
	if f, _, err := e.o.OpenTreeFile("svc", "data", "link"); err == nil {
		f.Close()
		t.Error("a symlink is listed as a symlink and is never served as a file")
	}
	// A listed file is replaced by a link to a file outside the tree.
	os.Remove(filepath.Join(e.root, "keep/a.txt"))
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(e.root, "keep/a.txt"))
	if f, _, err := e.o.OpenTreeFile("svc", "data", "keep/a.txt"); err == nil {
		f.Close()
		t.Error("a file swapped for a link to something outside must not be served")
	}
	// A listed directory is replaced by a link to a directory outside the tree.
	os.RemoveAll(filepath.Join(e.root, "repos"))
	os.Symlink(outside, filepath.Join(e.root, "repos"))
	write(t, outside, "x/HEAD", "outside head")
	if f, _, err := e.o.OpenTreeFile("svc", "data", "repos/x/HEAD"); err == nil {
		f.Close()
		t.Error("a directory swapped for a link to something outside must not be served")
	}
}

func TestATreeRootThatIsItselfASymlinkStillWorks(t *testing.T) {
	real := t.TempDir()
	write(t, real, "f.txt", "x")
	link := filepath.Join(t.TempDir(), "docker")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	o := &Owner{Services: []OwnerService{{Name: "svc", To: []string{"h"}, Trees: []TreeSubject{{Name: "data", Root: link}}}}, Out: t.TempDir()}
	o.Start()
	if _, err := o.Tree(bg, "svc", "data"); err != nil {
		t.Fatal(err)
	}
	f, _, err := o.OpenTreeFile("svc", "data", "f.txt")
	if err != nil {
		t.Fatalf("the home directory may be a link: %v", err)
	}
	f.Close()
}

func TestAListedFileReplacedByAFifoOrADirectoryIsNotOpened(t *testing.T) {
	e := newTreeOwner(t)
	e.o.Tree(bg, "svc", "data")
	os.Remove(filepath.Join(e.root, "keep/a.txt"))
	if err := syscall.Mkfifo(filepath.Join(e.root, "keep/a.txt"), 0o644); err != nil {
		t.Skipf("no fifos here: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		f, _, err := e.o.OpenTreeFile("svc", "data", "keep/a.txt")
		if err == nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO must not be served as a file")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("opening a FIFO blocks: the type must be checked before the file is opened")
	}
	os.Remove(filepath.Join(e.root, "keep/a.txt"))
	os.MkdirAll(filepath.Join(e.root, "keep/a.txt"), 0o755)
	if f, _, err := e.o.OpenTreeFile("svc", "data", "keep/a.txt"); err == nil {
		f.Close()
		t.Error("a directory where a file was listed")
	}
}

func TestATreeCanHaveASourceThatIsCalledWhenItsManifestIsRebuilt(t *testing.T) {
	dirA, dirB := t.TempDir(), t.TempDir()
	write(t, dirA, "css/a.css", "from the first extraction")
	write(t, dirB, "css/a.css", "from the second extraction")
	write(t, dirB, "new.txt", "added")
	calls := 0
	current := dirA
	var srcErr error
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	o := &Owner{Services: []OwnerService{{Name: "svc", To: []string{"h"}, Trees: []TreeSubject{{Name: "custom", Root: "/ignored",
		Source: func(context.Context) (string, error) { calls++; return current, srcErr }}}}}, Out: t.TempDir(), Now: func() time.Time { return now }}
	o.Start()
	m, err := o.Tree(bg, "svc", "custom")
	if err != nil || paths(m.Manifest) != "css,css/a.css" || calls != 1 {
		t.Fatalf("%v %v (%d calls)", paths(m.Manifest), err, calls)
	}
	o.Tree(bg, "svc", "custom")
	if calls != 1 {
		t.Error("within the TTL the source is not asked again")
	}
	f, _, err := o.OpenTreeFile("svc", "custom", "css/a.css")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "from the first extraction" {
		t.Errorf("%q", b)
	}
	// The source now points somewhere else: after the TTL the manifest and the files follow it, and what only the old root had is gone.
	current = dirB
	now = now.Add(treeTTL + time.Second)
	m, err = o.Tree(bg, "svc", "custom")
	if err != nil || paths(m.Manifest) != "css,css/a.css,new.txt" || calls != 2 {
		t.Fatalf("%v %v (%d calls)", paths(m.Manifest), err, calls)
	}
	f, _, err = o.OpenTreeFile("svc", "custom", "css/a.css")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(f)
	f.Close()
	if string(b) != "from the second extraction" {
		t.Errorf("files come from the root the manifest was made from: %q", b)
	}
	// A source that fails is an error, and the previous manifest is not served as if it were new.
	srcErr = errors.New("kutt is not running")
	now = now.Add(treeTTL + time.Second)
	if _, err := o.Tree(bg, "svc", "custom"); err == nil || !strings.Contains(err.Error(), "kutt is not running") {
		t.Errorf("%v", err)
	}
}
