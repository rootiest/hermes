// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func walk(t *testing.T, root string, excludes ...string) *Manifest {
	t.Helper()
	m, err := Walk(bg, root, excludes, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func paths(m *Manifest) string {
	var p []string
	for _, e := range m.Entries {
		p = append(p, e.Path)
	}
	return strings.Join(p, ",")
}

func TestExcluded(t *testing.T) {
	for _, c := range []struct {
		rel      string
		patterns []string
		want     bool
	}{
		{"gitea/queues", []string{"gitea/queues"}, true},
		{"gitea/queues/000001.log", []string{"gitea/queues"}, true},
		{"gitea/queues2", []string{"gitea/queues"}, false},
		{"other/gitea/queues", []string{"gitea/queues"}, false}, // anchored at the root
		{"gitea/queues", []string{"/gitea/queues/"}, true},      // slashes at the ends are tolerated
		{"a/b.tar.gz", []string{"*.tar.gz"}, true},
		{"b.tar.gz", []string{"*.tar.gz"}, true},
		{"a/b.tar", []string{"*.tar.gz"}, false},
		{"gitea/x.db", []string{"gitea/*.db"}, true},
		{"gitea/sub/x.db", []string{"gitea/*.db"}, false}, // a slash in the pattern matches the whole path
		{"cache1/deep/file", []string{"cache*"}, true},    // a glob that names a directory leaves out what is under it
		{"keep/file", []string{"cache*"}, false},
		{"anything", []string{""}, false},
		{"anything", nil, false},
	} {
		if got := Excluded(c.rel, c.patterns); got != c.want {
			t.Errorf("Excluded(%q, %q) = %v, want %v", c.rel, c.patterns, got, c.want)
		}
	}
}

func TestWalkRecordsFilesDirsAndSymlinksAndNeverFollowsThem(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	write(t, outside, "secret.txt", "not in the tree")
	write(t, root, "a/one.txt", "one")
	write(t, root, "a/b/two.txt", "two")
	write(t, root, "empty/.keep", "")
	if err := os.Symlink("a/one.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil { // a link to a directory elsewhere
		t.Fatal(err)
	}
	m := walk(t, root)
	if got := paths(m); got != "a,a/b,a/b/two.txt,a/one.txt,empty,empty/.keep,escape,link" {
		t.Errorf("paths (sorted, links included, nothing from outside): %s", got)
	}
	by := map[string]Entry{}
	for _, e := range m.Entries {
		by[e.Path] = e
	}
	if e := by["a/one.txt"]; e.Type != "file" || e.Size != 3 || e.SHA256 != sum([]byte("one")) || e.Mode != 0o644 {
		t.Errorf("a file: %+v", e)
	}
	if e := by["link"]; e.Type != "symlink" || e.Link != "a/one.txt" || e.SHA256 != "" {
		t.Errorf("a symlink is recorded with its target and not followed: %+v", e)
	}
	if e := by["escape"]; e.Type != "symlink" || e.Link != outside {
		t.Errorf("a link to a directory is not walked: %+v", e)
	}
	if by["a"].Type != "dir" || by["a"].SHA256 != "" {
		t.Errorf("a directory: %+v", by["a"])
	}
	if m.Bytes() != 6 {
		t.Errorf("bytes: %d", m.Bytes())
	}
}

func TestWalkSkipsSocketsAndWithoutHashLeavesHashesOut(t *testing.T) {
	root, err := os.MkdirTemp("", "w") // a short path: unix socket paths are limited to about 100 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	write(t, root, "f", "x")
	ln, err := net.Listen("unix", filepath.Join(root, "s.sock"))
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	defer ln.Close()
	m, err := Walk(bg, root, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if paths(m) != "f" || len(m.Skipped) != 1 || m.Skipped[0] != "s.sock" {
		t.Errorf("a socket is skipped and reported: %s %v", paths(m), m.Skipped)
	}
	if m.Entries[0].SHA256 != "" || m.Entries[0].Size != 1 {
		t.Errorf("no hash when hash is false: %+v", m.Entries[0])
	}
}

func TestWalkExcludesDirectoriesWithoutReadingThem(t *testing.T) {
	root := t.TempDir()
	write(t, root, "keep/a", "a")
	write(t, root, "gitea/queues/x", "x")
	write(t, root, "gitea/real", "r")
	write(t, root, "bundle.tar.gz", "big")
	locked := filepath.Join(root, "gitea", "queues")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o755)
	m := walk(t, root, "gitea/queues", "*.tar.gz")
	if got := paths(m); got != "gitea,gitea/real,keep,keep/a" {
		t.Errorf("excluded directories are skipped, even unreadable ones: %s", got)
	}
}

func TestTheHashCacheSavesRehashingAndIsInvalidatedByAChange(t *testing.T) {
	root := t.TempDir()
	write(t, root, "f", "content")
	cache := HashCache{}
	m1, _ := Walk(bg, root, nil, true, cache)
	if cache["f"].SHA != sum([]byte("content")) || m1.Entries[0].SHA256 != cache["f"].SHA {
		t.Fatalf("the cache is filled: %+v", cache)
	}
	// A cache entry with the same size and mtime is believed (that is what saves the read), whatever it says.
	c := cache["f"]
	c.SHA = "from the cache"
	cache["f"] = c
	if m, _ := Walk(bg, root, nil, true, cache); m.Entries[0].SHA256 != "from the cache" {
		t.Errorf("a matching size and mtime is trusted: %+v", m.Entries[0])
	}
	// A different mtime or size means a rehash.
	future := time.Now().Add(time.Hour)
	os.Chtimes(filepath.Join(root, "f"), future, future)
	if m, _ := Walk(bg, root, nil, true, cache); m.Entries[0].SHA256 != sum([]byte("content")) {
		t.Errorf("a new mtime rehashes: %+v", m.Entries[0])
	}
	write(t, root, "f", "longer content")
	if m, _ := Walk(bg, root, nil, true, cache); m.Entries[0].SHA256 != sum([]byte("longer content")) {
		t.Errorf("a new size rehashes: %+v", m.Entries[0])
	}
	if cache["f"].SHA != sum([]byte("longer content")) {
		t.Errorf("the cache follows: %+v", cache["f"])
	}
}

func TestWalkStopsWhenItsContextEndsAndRefusesANonDirectory(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a/b/c", "x")
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := Walk(ctx, root, nil, true, nil); err == nil {
		t.Error("a cancelled walk is an error")
	}
	if _, err := Walk(bg, filepath.Join(root, "a/b/c"), nil, true, nil); err == nil {
		t.Error("a file is not a tree")
	}
	if _, err := Walk(bg, filepath.Join(root, "absent"), nil, true, nil); err == nil {
		t.Error("a missing root is an error")
	}
}

func TestPlanCopy(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, src, "same", "s")
	write(t, dst, "same", "s")
	if p := PlanCopy(walk(t, dst), walk(t, src)); !p.Empty() || p.Bytes() != 0 {
		t.Fatalf("identical trees: %+v", p)
	}
	// Only the modification time differs: nothing to copy.
	future := time.Now().Add(2 * time.Hour)
	os.Chtimes(filepath.Join(src, "same"), future, future)
	if p := PlanCopy(walk(t, dst), walk(t, src)); !p.Empty() {
		t.Errorf("an mtime-only difference is not a change: %+v", p)
	}
	write(t, src, "new.txt", "new")
	write(t, src, "newdir/inner", "i")
	write(t, src, "changed", "after")
	write(t, dst, "changed", "before")
	write(t, dst, "gone/deep/er.txt", "x")
	write(t, src, "modeonly", "m")
	write(t, dst, "modeonly", "m")
	os.Chmod(filepath.Join(src, "modeonly"), 0o600)
	p := PlanCopy(walk(t, dst), walk(t, src))
	var fetch []string
	for _, e := range p.Fetch {
		fetch = append(fetch, e.Path)
	}
	sort.Strings(fetch)
	if strings.Join(fetch, ",") != "changed,modeonly,new.txt,newdir/inner" {
		t.Errorf("fetch: %v", fetch)
	}
	if len(p.Mkdir) != 1 || p.Mkdir[0].Path != "newdir" {
		t.Errorf("mkdir: %+v", p.Mkdir)
	}
	if strings.Join(p.Delete, ",") != "gone/deep/er.txt,gone/deep,gone" {
		t.Errorf("delete, deepest first: %v", p.Delete)
	}
	if p.Bytes() != int64(len("after")+len("m")+len("new")+len("i")) {
		t.Errorf("bytes to fetch: %d", p.Bytes())
	}
}

// apply performs a plan with plain file copies, as the real fetcher will: it is what proves a plan is complete.
func apply(t *testing.T, p CopyPlan, src, dst string) {
	t.Helper()
	for _, d := range p.Delete {
		if err := os.RemoveAll(filepath.Join(dst, filepath.FromSlash(d))); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range p.Mkdir {
		path := filepath.Join(dst, filepath.FromSlash(e.Path))
		if fi, err := os.Lstat(path); err == nil && !fi.IsDir() {
			os.Remove(path)
		}
		os.MkdirAll(path, e.Mode)
		os.Chmod(path, e.Mode)
	}
	for _, e := range p.Fetch {
		path := filepath.Join(dst, filepath.FromSlash(e.Path))
		os.RemoveAll(path)
		os.MkdirAll(filepath.Dir(path), 0o755)
		if e.Type == "symlink" {
			if err := os.Symlink(e.Link, path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(e.Path)))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, e.Mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(path, e.Mode)
	}
}

// randomTree makes a tree out of a small vocabulary of names, so that two random trees share paths with different types and contents.
func randomTree(t *testing.T, r *rand.Rand, root string) {
	t.Helper()
	names := []string{"a", "b", "c", "d"}
	var build func(dir string, depth int)
	build = func(dir string, depth int) {
		for _, n := range names {
			if r.Intn(3) == 0 {
				continue
			}
			p := filepath.Join(dir, n)
			switch k := r.Intn(5); {
			case k == 0 && depth < 3:
				os.MkdirAll(p, 0o755)
				build(p, depth+1)
			case k == 1:
				os.Symlink(fmt.Sprintf("target%d", r.Intn(3)), p)
			default:
				os.WriteFile(p, []byte(fmt.Sprintf("content %d", r.Intn(3))), os.FileMode([]int{0o644, 0o600, 0o755}[r.Intn(3)]))
			}
		}
	}
	build(root, 0)
}

func TestApplyingAPlanMakesTheReplicaIdenticalAndTheNextPlanEmpty(t *testing.T) {
	for seed := int64(1); seed <= 60; seed++ {
		r := rand.New(rand.NewSource(seed))
		src, dst := t.TempDir(), t.TempDir()
		randomTree(t, r, src)
		randomTree(t, r, dst)
		p := PlanCopy(walk(t, dst), walk(t, src))
		apply(t, p, src, dst)
		again := PlanCopy(walk(t, dst), walk(t, src))
		if !again.Empty() {
			t.Fatalf("seed %d: after applying the plan a second plan is not empty: %+v", seed, again)
		}
		if res := CompareTrees(walk(t, src), walk(t, dst), 0); res.Verdict != Match {
			t.Fatalf("seed %d: the replica does not match its source: %+v", seed, res)
		}
	}
}

func TestCompareTrees(t *testing.T) {
	src, rep := t.TempDir(), t.TempDir()
	for _, root := range []string{src, rep} {
		write(t, root, "same", "s")
		write(t, root, "d/inner", "i")
	}
	if r := CompareTrees(walk(t, src), walk(t, rep), 0); r.Verdict != Match || len(r.Diffs) != 0 {
		t.Errorf("identical: %+v", r)
	}
	write(t, src, "only-src", "x")
	write(t, rep, "only-rep", "y")
	write(t, src, "changed", "one")
	write(t, rep, "changed", "two")
	if err := os.Symlink("a", filepath.Join(src, "lnk")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b", filepath.Join(rep, "lnk")); err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Join(src, "same"), 0o600)
	write(t, src, "kind", "file in the source")
	os.MkdirAll(filepath.Join(rep, "kind"), 0o755)
	r := CompareTrees(walk(t, src), walk(t, rep), 0)
	got := map[string]string{}
	for _, d := range r.Diffs {
		got[d.Path] = d.Kind
	}
	want := map[string]string{"only-src": "missing", "only-rep": "extra", "changed": "differs", "lnk": "differs", "same": "differs", "kind": "differs"}
	if r.Verdict != Mismatch || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("verdict %s, diffs %v, want %v", r.Verdict, got, want)
	}
}

func TestAFileThatWasStillChangingIsMovingNotAMismatch(t *testing.T) {
	src, rep := t.TempDir(), t.TempDir()
	write(t, src, "log-like", "newer")
	write(t, rep, "log-like", "older")
	write(t, src, "stable", "x")
	write(t, rep, "stable", "x")
	old := time.Now().Add(-time.Hour)
	for _, root := range []string{src, rep} {
		os.Chtimes(filepath.Join(root, "stable"), old, old)
	}
	os.Chtimes(filepath.Join(rep, "log-like"), old, old)
	// The older copy was made 10 minutes ago; the source's file was modified after that.
	copyMade := time.Now().Add(-10 * time.Minute).UnixNano()
	r := CompareTrees(walk(t, src), walk(t, rep), copyMade)
	if r.Verdict != Explained || len(r.Diffs) != 1 || r.Diffs[0].Kind != "moving" {
		t.Errorf("a file modified after the older copy was made is moving: %+v", r)
	}
	// The same difference in a file that was NOT modified since the copy is a real mismatch.
	os.Chtimes(filepath.Join(src, "log-like"), old, old)
	if r := CompareTrees(walk(t, src), walk(t, rep), copyMade); r.Verdict != Mismatch || r.Diffs[0].Kind != "differs" {
		t.Errorf("an untouched file that differs is a mismatch: %+v", r)
	}
	// Without a copy time nothing is explained.
	os.Chtimes(filepath.Join(src, "log-like"), time.Now(), time.Now())
	if r := CompareTrees(walk(t, src), walk(t, rep), 0); r.Verdict != Mismatch {
		t.Errorf("no copy time given: %+v", r)
	}
	// A file missing from the replica that appeared after the copy is explained too; a new file in the replica never is.
	write(t, src, "appeared", "after the copy")
	if r := CompareTrees(walk(t, src), walk(t, rep), copyMade); r.Verdict == Match {
		t.Errorf("%+v", r)
	}
	var kinds []string
	for _, d := range CompareTrees(walk(t, src), walk(t, rep), copyMade).Diffs {
		kinds = append(kinds, d.Path+":"+d.Kind)
	}
	sort.Strings(kinds)
	if strings.Join(kinds, ",") != "appeared:missing,log-like:moving" {
		t.Errorf("%v", kinds)
	}
}

func TestTheCacheIsInvalidatedBySizeAloneAndByMtimeAlone(t *testing.T) {
	root := t.TempDir()
	write(t, root, "f", "abc")
	fixed := time.Unix(1_700_000_000, 0)
	os.Chtimes(filepath.Join(root, "f"), fixed, fixed)
	cache := HashCache{}
	Walk(bg, root, nil, true, cache)
	// The same mtime but another size (a file rewritten and its time put back).
	write(t, root, "f", "abcdef")
	os.Chtimes(filepath.Join(root, "f"), fixed, fixed)
	if m, _ := Walk(bg, root, nil, true, cache); m.Entries[0].SHA256 != sum([]byte("abcdef")) {
		t.Errorf("a different size must rehash even with the old mtime: %+v", m.Entries[0])
	}
}

func TestOnlyAFileMissingSinceTheCopyIsExplainedAndAnExtraFileNeverIs(t *testing.T) {
	src, rep := t.TempDir(), t.TempDir()
	write(t, src, "old", "x")
	write(t, rep, "old", "x")
	old := time.Now().Add(-time.Hour)
	for _, root := range []string{src, rep} {
		os.Chtimes(filepath.Join(root, "old"), old, old)
	}
	copyMade := time.Now().Add(-10 * time.Minute).UnixNano()

	write(t, src, "appeared", "after the copy")
	if r := CompareTrees(walk(t, src), walk(t, rep), copyMade); r.Verdict != Explained || r.Diffs[0].Kind != "missing" {
		t.Errorf("a file that appeared after the copy was made: %+v", r)
	}
	os.Chtimes(filepath.Join(src, "appeared"), old, old)
	if r := CompareTrees(walk(t, src), walk(t, rep), copyMade); r.Verdict != Mismatch {
		t.Errorf("a file that was already there before the copy and is missing: %+v", r)
	}
	os.Remove(filepath.Join(src, "appeared"))
	write(t, rep, "stray", "only in the replica")
	if r := CompareTrees(walk(t, src), walk(t, rep), copyMade); r.Verdict != Mismatch || r.Diffs[0].Kind != "extra" {
		t.Errorf("a file only the replica has is never explained: %+v", r)
	}
}

func TestAPathOnlyInTheOldCopyIsGoneWhenItsDirectoryChangedSinceAndStaleOtherwise(t *testing.T) {
	src, rep := t.TempDir(), t.TempDir()
	for _, root := range []string{src, rep} {
		write(t, root, "refs/heads/main", "m")
		write(t, root, "quiet/keep", "k")
		write(t, root, "top-level-stale", "left behind")
	}
	// A branch (a directory with a file) and a file were deleted on the source after the old copy was made.
	write(t, rep, "refs/heads/docs/og-more", "branch")
	write(t, rep, "refs/heads/gone-file", "x")
	// A stale file the copy failed to delete, in a directory that has not changed since.
	write(t, rep, "quiet/stale", "never deleted")
	old := time.Now().Add(-time.Hour)
	copyMade := time.Now().Add(-10 * time.Minute).UnixNano()
	for _, d := range []string{"quiet", "refs", "refs/heads"} {
		os.Chtimes(filepath.Join(src, d), old, old)
	}
	os.Chtimes(filepath.Join(src, "refs/heads"), time.Now(), time.Now()) // deleting an entry changed refs/heads after the copy
	os.Chtimes(filepath.Join(rep, "top-level-stale"), old, old)
	os.Remove(filepath.Join(src, "top-level-stale"))

	res := CompareTrees(walk(t, src), walk(t, rep), copyMade)
	kinds := map[string]string{}
	for _, d := range res.Diffs {
		kinds[d.Path] = d.Kind
	}
	want := map[string]string{"refs/heads/docs": "gone", "refs/heads/docs/og-more": "gone", "refs/heads/gone-file": "gone", "quiet/stale": "extra", "top-level-stale": "extra"}
	if len(kinds) != len(want) {
		t.Fatalf("diffs: %v", kinds)
	}
	for p, k := range want {
		if kinds[p] != k {
			t.Errorf("%s: %q, want %q (all: %v)", p, kinds[p], k, kinds)
		}
	}
	if res.Verdict != Mismatch {
		t.Errorf("a stale file is still a mismatch: %s", res.Verdict)
	}
	// With only the gone ones, the verdict is explained.
	os.Remove(filepath.Join(rep, "quiet/stale"))
	os.Remove(filepath.Join(rep, "top-level-stale"))
	if r := CompareTrees(walk(t, src), walk(t, rep), copyMade); r.Verdict != Explained {
		t.Errorf("only things deleted since the copy: %+v", r)
	}
	// Without a copy time nothing is explained.
	if r := CompareTrees(walk(t, src), walk(t, rep), 0); r.Verdict != Mismatch {
		t.Errorf("no copy time: %+v", r)
	}
}

func TestIgnoringModesLeavesContentTypeAndLinksComparedForAnOldCopyThatDoesNotKeepThem(t *testing.T) {
	src, rep := t.TempDir(), t.TempDir()
	for _, root := range []string{src, rep} {
		write(t, root, "images/logo.png", "PNG")
		write(t, root, "script.sh", "#!/bin/sh")
		os.Symlink("script.sh", filepath.Join(root, "link"))
	}
	os.Chmod(filepath.Join(src, "images"), 0o775) // the live volume: group-writable
	os.Chmod(filepath.Join(rep, "images"), 0o755) // the old copy, made under a umask
	os.Chmod(filepath.Join(src, "script.sh"), 0o755)
	os.Chmod(filepath.Join(rep, "script.sh"), 0o644)
	a, b := walk(t, src), walk(t, rep)
	if r := CompareTrees(a, b, 0); r.Verdict != Mismatch || len(r.Diffs) != 2 {
		t.Fatalf("modes count by default: %+v", r)
	}
	if r := CompareTreesWith(a, b, 0, CompareOptions{IgnoreMode: true}); r.Verdict != Match {
		t.Errorf("with modes ignored these two are the same: %+v", r)
	}
	// What still counts: content, type and a link's target.
	write(t, rep, "images/logo.png", "PNG but different")
	os.Remove(filepath.Join(rep, "link"))
	os.Symlink("elsewhere", filepath.Join(rep, "link"))
	write(t, src, "was-a-file", "x")
	os.MkdirAll(filepath.Join(rep, "was-a-file"), 0o755)
	r := CompareTreesWith(walk(t, src), walk(t, rep), 0, CompareOptions{IgnoreMode: true})
	got := map[string]bool{}
	for _, d := range r.Diffs {
		got[d.Path] = true
	}
	if r.Verdict != Mismatch || !got["images/logo.png"] || !got["link"] || !got["was-a-file"] {
		t.Errorf("content, a link target and a type change are still differences: %+v", r)
	}
	// Hermes's own copy always keeps the modes: the copy plan is not affected.
	if p := PlanCopy(rep2(t, rep), walk(t, src)); p.Empty() {
		t.Error("a plan still treats a different mode as a change")
	}
}

func rep2(t *testing.T, root string) *Manifest { t.Helper(); return walk(t, root) }
