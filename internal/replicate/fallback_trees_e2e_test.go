// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type treeWorld struct {
	t      *testing.T
	owner  *replicate.Owner
	srv    *httptest.Server
	fb     *replicate.Fallback
	db     *state.DB
	src    string // the live tree on the owner
	old    string // the old pull's copy on the fallback
	dir    string // Hermes's replicas directory
	stamp  string
	inst   string
	now    time.Time
	gets   atomic.Int64 // file fetches
	killed bool
	onFile func(rel string) // called when a file is about to be served
}

func newTreeWorld(t *testing.T, mode string) *treeWorld {
	t.Helper()
	root := t.TempDir()
	w := &treeWorld{t: t, src: filepath.Join(root, "owner", "data"), old: filepath.Join(root, "fallback", "standby", "data"), dir: filepath.Join(root, "fallback", "replicas"),
		stamp: filepath.Join(root, "owner", "STAMP"), inst: filepath.Join(root, "fallback", "LAST"), now: time.Now()}
	os.MkdirAll(w.src, 0o755)
	os.MkdirAll(w.old, 0o755)
	os.WriteFile(w.stamp, []byte("S1\n"), 0o644)
	os.WriteFile(w.inst, []byte("S1\n"), 0o644)
	w.owner = &replicate.Owner{Services: []replicate.OwnerService{{Name: "svc", Stamp: w.stamp, To: []string{"heracles"},
		Trees: []replicate.TreeSubject{{Name: "data", Root: w.src, Excludes: []string{"queues", "*.tar.gz"}}}}},
		Out: filepath.Join(root, "owner", "out"), Now: func() time.Time { return w.now }}
	if err := w.owner.Start(); err != nil {
		t.Fatal(err)
	}
	h := (&api.Server{Auth: who{api.Identity{Name: "heracles", Kind: "host"}}, Replica: w.owner}).Handler()
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/file") {
			w.gets.Add(1)
			if w.onFile != nil {
				w.onFile(r.URL.Query().Get("path"))
			}
		}
		h.ServeHTTP(rw, r)
	}))
	t.Cleanup(w.srv.Close)
	db, err := state.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	w.db = db
	w.fb = &replicate.Fallback{Dir: w.dir, State: db, Wait: time.Second, Killed: func() bool { return w.killed },
		Services: []replicate.FallbackService{{Name: "svc", OwnerURL: w.srv.URL, InstalledStamp: w.inst, Mode: mode, Every: time.Millisecond, Moving: time.Minute,
			Trees: []replicate.FallbackTree{{Name: "data", Standby: w.old, Excludes: []string{"queues", "*.tar.gz"}}}}}}
	return w
}

func (w *treeWorld) put(root, rel, content string, age time.Duration) {
	w.t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
	at := time.Now().Add(-age)
	os.Chtimes(p, at, at)
}

// cycle is one round of the old pull: a new stamp on both sides, then the owner's tick and the fallback's.
func (w *treeWorld) cycle(stamp string) {
	w.t.Helper()
	os.WriteFile(w.stamp, []byte(stamp+"\n"), 0o644)
	w.now = w.now.Add(time.Minute)
	w.owner.Tick(bg)
	os.WriteFile(w.inst, []byte(stamp+"\n"), 0o644)
	w.fb.Tick(bg)
}

func (w *treeWorld) runs() []state.ReplicaRun {
	r, err := w.db.ReplicaRuns(bg, "svc", "data/", time.Unix(0, 0), 100)
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func (w *treeWorld) replica() string { return filepath.Join(w.dir, "svc", "tree-data") }

func same(t *testing.T, a, b string) {
	t.Helper()
	ma, err := replicate.Walk(bg, a, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	mb, err := replicate.Walk(bg, b, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := replicate.CompareTrees(ma, mb, 0); r.Verdict != replicate.Match {
		t.Errorf("the trees differ: %+v", r.Diffs)
	}
}

func TestDryRunComparesTheSourceWithTheOldCopyAndCopiesNothing(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeDryRun)
	for _, root := range []string{w.src, w.old} {
		w.put(root, "repos/x/HEAD", "ref: main", time.Hour)
		w.put(root, "keep.txt", "keep", time.Hour)
	}
	w.put(w.src, "queues/q", "excluded", time.Hour)
	w.put(w.src, "big.tar.gz", "excluded", time.Hour)
	w.cycle("S1")
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictMatch || r[0].Kind != "files" || r[0].Subject != "data/" || r[0].Files != 4 {
		t.Fatalf("%+v", r)
	}
	if w.gets.Load() != 0 {
		t.Errorf("a dry-run fetches no file: %d", w.gets.Load())
	}
	if _, err := os.Stat(w.replica()); err == nil {
		t.Error("a dry-run makes no replica")
	}
}

func TestADifferenceIsAMismatchUnlessTheFileWasStillMoving(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeDryRun)
	w.put(w.src, "same", "x", time.Hour)
	w.put(w.old, "same", "x", time.Hour)
	w.put(w.src, "never-copied", "an old file the old pull never copied", time.Hour) // a real replication gap
	w.put(w.src, "just-written", "written seconds ago", time.Second)                 // changed after the old copy
	w.put(w.src, "changed", "new content", time.Hour)
	w.put(w.old, "changed", "old content!", time.Hour)
	w.put(w.old, "only-in-old", "stray", time.Hour)
	w.cycle("S1")
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictMismatch {
		t.Fatalf("%+v", r)
	}
	kinds := map[string]string{}
	for _, d := range r[0].Diffs {
		kinds[d.What] = d.Kind
	}
	want := map[string]string{"never-copied": "missing", "changed": "differs", "only-in-old": "extra", "just-written": "missing"}
	if len(kinds) != len(want) {
		t.Fatalf("diffs: %v", kinds)
	}
	for k, v := range want {
		if kinds[k] != v {
			t.Errorf("%s: %q, want %q (all: %v)", k, kinds[k], v, kinds)
		}
	}
	// ...but the file written seconds ago is explained, so removing the three real differences leaves an explained verdict.
	for _, rel := range []string{"never-copied", "changed", "only-in-old"} {
		os.Remove(filepath.Join(w.src, rel))
		os.Remove(filepath.Join(w.old, rel))
	}
	w.cycle("S2")
	if r := w.runs(); len(r) != 2 || r[0].Verdict != state.VerdictExplained || len(r[0].Diffs) != 1 || r[0].Diffs[0].What != "just-written" {
		t.Errorf("a file that appeared after the old copy was made is explained: %+v", r)
	}
	// Only moving differences: explained.
	w2 := newTreeWorld(t, manifest.ModeDryRun)
	w2.put(w2.src, "log", "line 1\nline 2", time.Second)
	w2.put(w2.old, "log", "line 1", time.Hour)
	w2.cycle("S1")
	if r := w2.runs(); len(r) != 1 || r[0].Verdict != state.VerdictExplained || r[0].Diffs[0].Kind != "moving" {
		t.Errorf("a file that changed since the old copy is moving: %+v", r)
	}
}

func TestOnModeCopiesTheTreeAndTheNextRoundTransfersNothing(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeOn)
	w.put(w.src, "repos/x/HEAD", "ref: main", time.Hour)
	w.put(w.src, "repos/x/objects/ab/cdef", "object", 2*time.Hour)
	w.put(w.src, "top.txt", "top", time.Hour)
	os.MkdirAll(filepath.Join(w.src, "empty-dir"), 0o755)
	os.Symlink("top.txt", filepath.Join(w.src, "link"))
	os.Chmod(filepath.Join(w.src, "top.txt"), 0o640)
	for _, rel := range []string{"repos/x/HEAD", "repos/x/objects/ab/cdef", "top.txt"} { // the old pull has the same
		b, _ := os.ReadFile(filepath.Join(w.src, rel))
		w.put(w.old, rel, string(b), time.Hour)
	}
	os.Symlink("top.txt", filepath.Join(w.old, "link"))
	os.MkdirAll(filepath.Join(w.old, "empty-dir"), 0o755)
	os.Chmod(filepath.Join(w.old, "top.txt"), 0o640)
	at := time.Now().Add(-time.Hour)
	for _, root := range []string{w.src, w.old} {
		for _, rel := range []string{"repos/x/HEAD", "top.txt"} {
			os.Chtimes(filepath.Join(root, rel), at, at)
		}
	}
	w.cycle("S1")
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictMatch || !strings.Contains(r[0].Summary, "copied 4 file(s)") {
		t.Fatalf("%+v", r)
	}
	same(t, w.src, w.replica())
	if fi, _ := os.Stat(filepath.Join(w.replica(), "top.txt")); fi.Mode().Perm() != 0o640 {
		t.Errorf("modes are kept: %v", fi.Mode())
	}
	if l, err := os.Readlink(filepath.Join(w.replica(), "link")); err != nil || l != "top.txt" {
		t.Errorf("a symlink is copied as a symlink: %q %v", l, err)
	}
	if fi, err := os.Stat(filepath.Join(w.replica(), "empty-dir")); err != nil || !fi.IsDir() {
		t.Errorf("an empty directory: %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(w.dir, "svc")); len(ents) != 1 {
		t.Errorf("only the tree is there: %v", ents)
	}
	first := w.gets.Load()
	if first != 3 {
		t.Errorf("three files were fetched: %d", first)
	}
	// Nothing changed: the next round fetches nothing.
	w.cycle("S2")
	if w.gets.Load() != first {
		t.Errorf("a second round with nothing changed fetched %d more", w.gets.Load()-first)
	}
	if r := w.runs(); len(r) != 2 || r[0].Verdict != state.VerdictMatch {
		t.Errorf("%+v", r)
	}
}

func TestOnlyWhatChangedIsFetchedAndWhatIsGoneIsRemoved(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeOn)
	for _, rel := range []string{"a", "b", "dir/c", "dir/deep/d", "type"} {
		w.put(w.src, rel, "v1-"+rel, time.Hour)
		w.put(w.old, rel, "v1-"+rel, time.Hour)
	}
	w.cycle("S1")
	base := w.gets.Load()
	// b changes, dir/deep disappears, "type" turns from a file into a directory, a new file appears.
	w.put(w.src, "b", "v2-b, longer", time.Hour+time.Second)
	os.RemoveAll(filepath.Join(w.src, "dir/deep"))
	os.Remove(filepath.Join(w.src, "type"))
	w.put(w.src, "type/inside", "now a directory", time.Hour)
	w.put(w.src, "new.txt", "new", time.Hour)
	w.cycle("S2")
	if got := w.gets.Load() - base; got != 3 {
		t.Errorf("b, type/inside and new.txt: %d fetches", got)
	}
	same(t, w.src, w.replica())
	if _, err := os.Stat(filepath.Join(w.replica(), "dir/deep")); err == nil {
		t.Error("what is gone on the owner is gone in the replica")
	}
	// ...and back: the directory becomes a file again.
	os.RemoveAll(filepath.Join(w.src, "type"))
	w.put(w.src, "type", "a file again", time.Hour)
	w.cycle("S3")
	same(t, w.src, w.replica())
}

func TestAFileThatChangesWhileItIsBeingCopiedIsNotAnErrorAndIsFetchedNextTime(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeOn)
	w.put(w.src, "busy.log", "line one\n", time.Hour)
	w.put(w.src, "calm", "calm", time.Hour)
	w.put(w.old, "busy.log", "line one\n", time.Hour)
	w.put(w.old, "calm", "calm", time.Hour)
	once := false
	w.onFile = func(rel string) {
		if rel == "busy.log" && !once {
			once = true
			f, _ := os.OpenFile(filepath.Join(w.src, "busy.log"), os.O_APPEND|os.O_WRONLY, 0)
			f.WriteString("line two, written between the manifest and the fetch\n")
			f.Close()
		}
	}
	w.cycle("S1")
	r := w.runs()
	if len(r) != 1 || r[0].Verdict == state.VerdictError || !strings.Contains(r[0].Summary, "1 changed while copying") {
		t.Fatalf("not an error: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(w.replica(), "busy.log")); err == nil {
		t.Error("a half-matching file is not kept")
	}
	if ents, _ := os.ReadDir(w.replica()); len(ents) != 1 {
		t.Errorf("no temporary files are left behind: %v", ents)
	}
	w.now = w.now.Add(time.Minute)
	w.cycle("S2")
	same(t, w.src, w.replica())
}

func TestTheByteBoundRefusesABigFirstCopyUntilItIsStartedByHand(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeOn)
	w.fb.Services[0].MaxBytes = 100
	w.put(w.src, "big", strings.Repeat("x", 500), time.Hour)
	w.put(w.old, "big", strings.Repeat("x", 500), time.Hour)
	w.cycle("S1")
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "--large") {
		t.Fatalf("%+v", r)
	}
	if w.gets.Load() != 0 {
		t.Error("nothing is fetched over the bound")
	}
	// By hand, with --large, it copies.
	run, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true, Large: true})
	if err != nil || run.Verdict != state.VerdictMatch {
		t.Fatalf("%+v %v", run, err)
	}
	same(t, w.src, w.replica())
	if _, err := w.fb.SyncTree(bg, "svc", "nope", replicate.TreeOptions{}); err == nil {
		t.Error("an unknown tree")
	}
}

func TestADryRunServiceCopiesOnlyWhenAPersonSaysApplyAndTheKillSwitchStopsEvenThat(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeDryRun)
	w.put(w.src, "f", "content", time.Hour)
	w.put(w.old, "f", "content", time.Hour)
	if run, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{}); err != nil || run.Verdict != state.VerdictMatch {
		t.Fatalf("%+v %v", run, err)
	}
	if _, err := os.Stat(w.replica()); err == nil {
		t.Fatal("without --apply nothing is copied")
	}
	w.killed = true
	if _, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.replica()); err == nil {
		t.Error("the kill switch stops a copy a person asked for")
	}
	w.killed = false
	if _, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	same(t, w.src, w.replica())
}

// hostile is an owner that sends whatever manifest it is told to.
func hostile(t *testing.T, entries []replicate.Entry, files map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/file"):
			rw.Write([]byte(files[r.URL.Query().Get("path")]))
		case strings.Contains(r.URL.Path, "/tree/"):
			json.NewEncoder(rw).Encode(replicate.TreeManifest{Service: "svc", Name: "data", TakenAt: time.Now(), Manifest: &replicate.Manifest{Entries: entries}})
		default:
			json.NewEncoder(rw).Encode(replicate.Index{Service: "svc", Gen: "g", Stamp: "S1", Paired: true})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func hostileFile(content string) replicate.Entry {
	return replicate.Entry{Type: "file", Size: int64(len(content)), Mode: 0o644, MTime: time.Now().UnixNano(), SHA256: hashOf(content)}
}

func TestAHostileManifestCannotWriteOutsideTheReplica(t *testing.T) {
	outside := t.TempDir()
	for name, entries := range map[string][]replicate.Entry{
		"a path that climbs out": {withPath(hostileFile("pwn"), "../escaped")},
		"a deeper climb":         {withPath(hostileFile("pwn"), "a/../../escaped")},
		"an absolute path":       {withPath(hostileFile("pwn"), filepath.Join(outside, "abs"))},
		"a path listed twice":    {withPath(hostileFile("a"), "dup"), withPath(hostileFile("b"), "dup")},
		"an empty path":          {withPath(hostileFile("pwn"), "")},
		"an unknown type":        {{Path: "dev", Type: "chardev"}},
		"a file with no hash":    {{Path: "nohash", Type: "file", Size: 3}},
	} {
		w := newTreeWorld(t, manifest.ModeOn)
		files := map[string]string{"../escaped": "pwn", "a/../../escaped": "pwn", filepath.Join(outside, "abs"): "pwn", "dup": "a"}
		srv := hostile(t, entries, files)
		w.fb.Services[0].OwnerURL = srv.URL
		w.put(w.old, "x", "x", time.Hour)
		w.fb.Tick(bg)
		r := w.runs()
		if len(r) != 1 || r[0].Verdict != state.VerdictError {
			t.Errorf("%s: %+v", name, r)
		}
		for _, p := range []string{filepath.Join(filepath.Dir(w.dir), "escaped"), filepath.Join(w.dir, "escaped"), filepath.Join(outside, "abs")} {
			if _, err := os.Stat(p); err == nil {
				t.Errorf("%s: %s was written", name, p)
			}
		}
		if _, err := os.Stat(w.replica()); err == nil {
			if ents, _ := os.ReadDir(w.replica()); len(ents) != 0 {
				t.Errorf("%s: nothing is applied from a manifest that failed its checks: %v", name, ents)
			}
		}
	}
}

func withPath(e replicate.Entry, p string) replicate.Entry { e.Path = p; return e }

func TestAManifestCannotWriteThroughASymlinkItPlantsInTheReplica(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeOn)
	outside := t.TempDir()
	entries := []replicate.Entry{
		{Path: "link", Type: "symlink", Link: outside, Mode: 0o777, MTime: time.Now().UnixNano()},
		withPath(hostileFile("pwned"), "link/pwned.txt"),
		withPath(hostileFile("fine"), "fine.txt"),
	}
	srv := hostile(t, entries, map[string]string{"link/pwned.txt": "pwned", "fine.txt": "fine"})
	w.fb.Services[0].OwnerURL = srv.URL
	w.put(w.old, "x", "x", time.Hour)
	w.fb.Tick(bg)
	if _, err := os.Stat(filepath.Join(outside, "pwned.txt")); err == nil {
		t.Fatal("a file was written through the symlink the manifest itself planted")
	}
	if b, err := os.ReadFile(filepath.Join(w.replica(), "fine.txt")); err != nil || string(b) != "fine" {
		t.Errorf("the honest entries are still applied: %q %v", b, err)
	}
	if r := w.runs(); len(r) != 1 || !strings.Contains(r[0].Summary, "failed") {
		t.Errorf("the refused entry is reported: %+v", r)
	}
}

func hashOf(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func TestACopyKeepsTheSourcesModificationTimeSoARealDifferenceIsNotCalledMoving(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeOn)
	w.put(w.src, "stale", "what the owner has", 3*time.Hour)
	w.put(w.old, "stale", "what the old pull has, different", 3*time.Hour) // an old file whose copy is wrong
	w.cycle("S1")
	fi, err := os.Stat(filepath.Join(w.replica(), "stale"))
	if err != nil {
		t.Fatal(err)
	}
	if age := time.Since(fi.ModTime()); age < 2*time.Hour {
		t.Errorf("the copy has the source's mtime, not the time of the copy: %v old", age)
	}
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictMismatch {
		t.Errorf("an old file that differs is a mismatch: %+v", r)
	}
}

func TestAFileRewrittenInPlaceWithTheSameSizeIsCaughtByItsHash(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeOn)
	w.put(w.src, "f", "AAAAAAAA", time.Hour)
	w.put(w.old, "f", "AAAAAAAA", time.Hour)
	w.onFile = func(rel string) {
		if rel == "f" {
			os.WriteFile(filepath.Join(w.src, "f"), []byte("BBBBBBBB"), 0o644) // same length, different bytes
		}
	}
	w.cycle("S1")
	if _, err := os.Stat(filepath.Join(w.replica(), "f")); err == nil {
		t.Error("bytes that do not match the manifest's hash are not kept, whatever their length")
	}
	if r := w.runs(); len(r) != 1 || !strings.Contains(r[0].Summary, "1 changed while copying") {
		t.Errorf("%+v", r)
	}
}

func TestABigManifestIsReadInFull(t *testing.T) {
	var entries []replicate.Entry
	for i := 0; i < 20000; i++ { // about two megabytes of JSON: more than an index is allowed to be
		entries = append(entries, replicate.Entry{Path: "d/" + strings.Repeat("x", 40) + sprint(i), Type: "dir", Mode: 0o755, MTime: 1})
	}
	w := newTreeWorld(t, manifest.ModeDryRun)
	w.fb.Services[0].OwnerURL = hostile(t, entries, nil).URL
	w.put(w.old, "x", "x", time.Hour)
	w.fb.Tick(bg)
	r := w.runs()
	if len(r) != 1 || r[0].Verdict == state.VerdictError || r[0].Files != 20000 {
		t.Fatalf("a manifest of 20,000 entries is read in full (this was 'unexpected EOF' at a 1 MB limit): %+v", r)
	}
	if len(r[0].Diffs) != 50 {
		t.Errorf("the stored differences are capped at 50: %d", len(r[0].Diffs))
	}
}

func sprint(i int) string { return strings.TrimSpace(strings.Repeat(" ", 0) + itoa(i)) }

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestAnEndlessManifestIsRefused(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeDryRun)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tree/") {
			rw.Write([]byte(`{"manifest":{"entries":[`))
			chunk := []byte(strings.Repeat(`{"path":"a","type":"dir"},`, 4000))
			for i := 0; i < 60; i++ { // 6 MB, past the 3 MB bound set below
				if _, err := rw.Write(chunk); err != nil {
					return
				}
			}
			return
		}
		json.NewEncoder(rw).Encode(replicate.Index{Service: "svc", Gen: "g", Stamp: "S1", Paired: true})
	}))
	defer srv.Close()
	w.fb.Services[0].OwnerURL = srv.URL
	w.fb.MaxManifest = 3 << 20
	w.put(w.old, "x", "x", time.Hour)
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "larger than 3145728") {
		t.Errorf("%+v", r)
	}
}

func TestANormalWaitIsSilentAndASlowOneIsSaidOnce(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	w.fb.Now = func() time.Time { return now }
	var logs []string
	w.fb.Logf = func(f string, a ...any) { logs = append(logs, f) }
	w.owner.Tick(bg)
	w.install("OLDER") // the old pull has installed something else than Hermes's snapshot
	for i := 0; i < 5; i++ {
		w.fb.Tick(bg)
		now = now.Add(time.Minute)
	}
	if len(logs) != 0 {
		t.Errorf("a wait of a few minutes is the old pull's normal pace: %v", logs)
	}
	for i := 0; i < 8; i++ {
		w.fb.Tick(bg)
		now = now.Add(time.Minute)
	}
	n := 0
	for _, l := range logs {
		if strings.Contains(l, "waiting") || strings.Contains(l, "%s (for %s)") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("a wait past ten minutes is said once, not every cycle: %d in %v", n, logs)
	}
	// Once the old pull catches up the wait ends, and a later one starts its clock again.
	w.install("S1")
	w.fb.Tick(bg)
	logs = nil
	w.install("OLDER")
	w.setStamp("S2")
	w.owner.Tick(bg)
	for i := 0; i < 3; i++ {
		now = now.Add(time.Minute)
		w.fb.Tick(bg)
	}
	if len(logs) != 0 {
		t.Errorf("a new wait starts from zero: %v", logs)
	}
}

func TestAnOldCopyThatDoesNotKeepModesIsComparedWithoutThemWhenTheManifestSaysSo(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		w := newTreeWorld(t, manifest.ModeDryRun)
		w.fb.Services[0].Trees[0].IgnoreMode = ignore
		w.put(w.src, "images/logo.png", "PNG", time.Hour)
		w.put(w.old, "images/logo.png", "PNG", time.Hour)
		os.Chmod(filepath.Join(w.src, "images"), 0o775)
		os.Chmod(filepath.Join(w.old, "images"), 0o755)
		w.cycle("S1")
		r := w.runs()
		want := state.VerdictMismatch
		if ignore {
			want = state.VerdictMatch
		}
		if len(r) != 1 || r[0].Verdict != want {
			t.Errorf("ignore_mode=%v: %+v", ignore, r)
		}
	}
}

// A sync by hand runs with no tick before it: its first error is recorded, not a panic (2026-10-23: a nil map, on Gitea's first copy to Prometheus).
func TestASyncByHandBeforeAnyTickRecordsItsError(t *testing.T) {
	w := newTreeWorld(t, manifest.ModeOn)
	w.fb.Services[0].MaxBytes = 100
	w.put(w.src, "big", strings.Repeat("x", 500), time.Hour)
	run, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true})
	if err == nil || run.Verdict != state.VerdictError || !strings.Contains(err.Error(), "--large") {
		t.Fatalf("%+v %v", run, err)
	}
}
