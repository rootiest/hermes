// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// stageWorld is a backup lending one service to the home "atlas", and the home's own copy of it.
type stageWorld struct {
	t            *testing.T
	lender       *replicate.Lender
	srv          *httptest.Server
	backup, home string // the backup's standby tree, the home's tree
	db, bolt     string // the backup's databases
	stage        string
	onFile       func(rel string)
}

func newStageWorld(t *testing.T) *stageWorld {
	t.Helper()
	root := t.TempDir()
	w := &stageWorld{t: t, backup: filepath.Join(root, "backup", "data"), home: filepath.Join(root, "home", "data"),
		db: filepath.Join(root, "backup", "gitea.db"), bolt: filepath.Join(root, "backup", "portainer.db"), stage: filepath.Join(root, "home", ".stage")}
	os.MkdirAll(w.backup, 0o755)
	os.MkdirAll(w.home, 0o755)
	exec(t, w.db, "CREATE TABLE t (x)", "INSERT INTO t VALUES ('from the backup')")
	os.WriteFile(w.bolt, []byte("bolt at rest"), 0o600)
	w.lender = &replicate.Lender{Out: filepath.Join(root, "backup", "lend")}
	h := (&api.Server{Auth: who{api.Identity{Name: "atlas", Kind: "host"}}, Lend: w.lender}).Handler()
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/file") && w.onFile != nil {
			w.onFile(r.URL.Query().Get("path"))
		}
		h.ServeHTTP(rw, r)
	}))
	t.Cleanup(w.srv.Close)
	return w
}

var stageExcludes = []string{"queues", "gitea.db*"}

func (w *stageWorld) lend() {
	w.t.Helper()
	err := w.lender.Lend(bg, "atlas", []replicate.OwnerService{
		{Name: "gitea", Subjects: []replicate.Subject{{Name: "d0.db", Src: w.db}}, Trees: []replicate.TreeSubject{{Name: "d1", Root: w.backup, Excludes: stageExcludes}}},
		{Name: "portainer", Subjects: []replicate.Subject{{Name: "d0", Src: w.bolt, Plain: true}}},
	}, 10*time.Minute)
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *stageWorld) stager() *replicate.Stager {
	return &replicate.Stager{From: w.srv.URL, Dir: w.stage, Wait: time.Second}
}

func (w *stageWorld) gitea(ignoreMode bool) replicate.StagedService {
	return replicate.StagedService{Name: "gitea", Subjects: []replicate.StagedSubject{{Name: "d0.db", SQLite: true}},
		Trees: []replicate.StagedTree{{Name: "d1", Home: w.home, Excludes: stageExcludes, IgnoreMode: ignoreMode}}}
}

func put(t *testing.T, root, rel, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	os.Chmod(p, mode)
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestStagingTakesTheBackupsCopyAndNeverTouchesTheHomes(t *testing.T) {
	w := newStageWorld(t)
	put(t, w.backup, "same.txt", "unchanged", 0o644)
	put(t, w.backup, "changed.txt", "the backup's", 0o644)
	put(t, w.backup, "new/deep.txt", "new on the backup", 0o640)
	put(t, w.backup, "queues/q", "the backup's queue (not lent)", 0o644)
	os.Symlink("same.txt", filepath.Join(w.backup, "link"))
	os.Chmod(filepath.Join(w.backup, "new"), 0o750)
	put(t, w.home, "same.txt", "unchanged", 0o644)
	put(t, w.home, "changed.txt", "the home's", 0o644)
	put(t, w.home, "gone.txt", "deleted on the backup", 0o644)
	put(t, w.home, "queues/q", "the home's queue", 0o644)
	put(t, w.home, "gitea.db", "the home's database", 0o644)
	w.lend()

	st := w.stager()
	got, err := st.Stage(bg, w.gitea(false))
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(w.stage, "gitea", "d1")
	// the staged tree is the backup's, exactly, without what is excluded
	ms, _ := replicate.Walk(bg, staged, nil, true, nil)
	mb, _ := replicate.Walk(bg, w.backup, stageExcludes, true, nil)
	if r := replicate.CompareTrees(ms, mb, 0); r.Verdict != replicate.Match {
		t.Errorf("the staged tree is not the backup's: %+v", r.Diffs)
	}
	for _, p := range []string{"queues", "gone.txt", "gitea.db"} {
		if _, err := os.Lstat(filepath.Join(staged, p)); err == nil {
			t.Errorf("%s is staged", p)
		}
	}
	if read(t, filepath.Join(staged, "changed.txt")) != "the backup's" || read(t, filepath.Join(staged, "new/deep.txt")) != "new on the backup" {
		t.Error("the backup's files")
	}
	if l, _ := os.Readlink(filepath.Join(staged, "link")); l != "same.txt" {
		t.Errorf("link: %q", l)
	}
	if fi, _ := os.Stat(filepath.Join(staged, "new")); fi.Mode().Perm() != 0o750 {
		t.Errorf("directory mode: %v", fi.Mode().Perm())
	}
	// an unchanged file is a hard link to the home's; a changed one is a new file and the home's is as it was
	a, _ := os.Stat(filepath.Join(staged, "same.txt"))
	b, _ := os.Stat(filepath.Join(w.home, "same.txt"))
	if !os.SameFile(a, b) {
		t.Error("an unchanged file is linked, not fetched")
	}
	if read(t, filepath.Join(w.home, "changed.txt")) != "the home's" || read(t, filepath.Join(w.home, "gone.txt")) != "deleted on the backup" ||
		read(t, filepath.Join(w.home, "queues/q")) != "the home's queue" {
		t.Error("the home's own files are never touched")
	}
	if got.Linked != 3 || got.Fetched != 3 || got.Bytes <= int64(len("the backup'snew on the backup")) {
		t.Errorf("counts: %+v", got)
	}
	// the database: the backup's, checked
	exec(t, filepath.Join(w.stage, "gitea", "d0.db"), "SELECT x FROM t")
	if !strings.Contains(read(t, filepath.Join(w.stage, "gitea", "d0.db")), "from the backup") {
		t.Error("the backup's database")
	}
	if read(t, filepath.Join(w.home, "gitea.db")) != "the home's database" {
		t.Error("the home's database is untouched")
	}
	// a plain database
	if _, err := st.Stage(bg, replicate.StagedService{Name: "portainer", Subjects: []replicate.StagedSubject{{Name: "d0"}}}); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(w.stage, "portainer", "d0")) != "bolt at rest" {
		t.Error("plain")
	}
	// staging again (a resumed plan) starts over and comes to the same
	put(t, staged, "stray", "left by an earlier attempt", 0o644)
	if _, err := st.Stage(bg, w.gitea(false)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(staged, "stray")); err == nil {
		t.Error("an earlier attempt's leftovers are removed")
	}
	if read(t, filepath.Join(w.home, "same.txt")) != "unchanged" {
		t.Error("removing the staging folder removes links only")
	}
}

func TestStagingWithoutTheHomesTreeFetchesEverything(t *testing.T) {
	w := newStageWorld(t)
	put(t, w.backup, "a/b.txt", "x", 0o644)
	os.RemoveAll(w.home)
	w.lend()
	got, err := w.stager().Stage(bg, w.gitea(false))
	if err != nil || got.Fetched != 1 || got.Linked != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	if fi, _ := os.Stat(filepath.Join(w.stage, "gitea", "d1")); fi.Mode().Perm() != 0o755 {
		t.Errorf("a new tree's root: %v", fi.Mode().Perm())
	}
}

func TestStagingKeepsTheHomesModesWhereTheyAreNotCompared(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		w := newStageWorld(t)
		put(t, w.backup, "f", "same content", 0o644)
		put(t, w.home, "f", "same content", 0o600)
		os.MkdirAll(filepath.Join(w.backup, "d"), 0o755)
		os.MkdirAll(filepath.Join(w.home, "d"), 0o700)
		w.lend()
		got, err := w.stager().Stage(bg, w.gitea(ignore))
		if err != nil {
			t.Fatal(err)
		}
		f, _ := os.Stat(filepath.Join(w.stage, "gitea", "d1", "f"))
		d, _ := os.Stat(filepath.Join(w.stage, "gitea", "d1", "d"))
		switch {
		case ignore && (f.Mode().Perm() != 0o600 || d.Mode().Perm() != 0o700 || got.Fetched != 0):
			t.Errorf("ignore_mode keeps the home's: %v %v %+v", f.Mode().Perm(), d.Mode().Perm(), got)
		case !ignore && (f.Mode().Perm() != 0o644 || d.Mode().Perm() != 0o755 || got.Fetched != 1):
			t.Errorf("otherwise the backup's: %v %v %+v", f.Mode().Perm(), d.Mode().Perm(), got)
		}
		if h, _ := os.Stat(filepath.Join(w.home, "f")); h.Mode().Perm() != 0o600 {
			t.Error("the home's file keeps its mode (a link is never chmodded)")
		}
	}
}

func TestStagingFetchesWhatTheHomeCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	w := newStageWorld(t)
	put(t, w.backup, "secret/key", "the backup's key", 0o600)
	put(t, w.home, "secret/key", "the home's key", 0o600)
	os.Chmod(filepath.Join(w.home, "secret"), 0o000)
	t.Cleanup(func() { os.Chmod(filepath.Join(w.home, "secret"), 0o755) })
	w.lend()
	got, err := w.stager().Stage(bg, w.gitea(false))
	if err != nil || got.Fetched != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if read(t, filepath.Join(w.stage, "gitea", "d1", "secret", "key")) != "the backup's key" {
		t.Error("fetched")
	}
}

func TestStagingRefusesWhatIsNotTheBackupsAtRest(t *testing.T) {
	w := newStageWorld(t)
	put(t, w.backup, "f", "at rest", 0o644)
	w.lend()
	w.onFile = func(string) { os.WriteFile(filepath.Join(w.backup, "f"), []byte("written meanwhile"), 0o644) }
	if _, err := w.stager().Stage(bg, w.gitea(false)); !errors.Is(err, replicate.ErrChangedWhileStaging) {
		t.Errorf("a file that changed: %v", err)
	}
	w.onFile = nil
	// a database the backup does not lend
	if _, err := w.stager().Stage(bg, replicate.StagedService{Name: "gitea", Subjects: []replicate.StagedSubject{{Name: "d9.db", SQLite: true}}}); err == nil ||
		!strings.Contains(err.Error(), "does not lend") {
		t.Errorf("a missing database: %v", err)
	}
	// nothing once the window is closed
	w.lender.Close()
	if _, err := w.stager().Stage(bg, w.gitea(false)); err == nil {
		t.Error("the window is closed")
	}
}

func TestStagingRefusesADatabaseThatIsNotOne(t *testing.T) {
	w := newStageWorld(t)
	w.lend()
	// the plain copy is not SQLite: staged as SQLite it fails quick_check
	if _, err := w.stager().Stage(bg, replicate.StagedService{Name: "portainer", Subjects: []replicate.StagedSubject{{Name: "d0", SQLite: true}}}); err == nil {
		t.Error("quick_check")
	}
}

func TestStagingChecksAFileWithTheHomesSizeAndTime(t *testing.T) {
	w := newStageWorld(t)
	put(t, w.backup, "f", "backup!", 0o644)
	put(t, w.home, "f", "home!!!", 0o644)
	at := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	os.Chtimes(filepath.Join(w.backup, "f"), at, at)
	os.Chtimes(filepath.Join(w.home, "f"), at, at) // the same size and time: only the hash tells them apart
	w.lend()
	if _, err := w.stager().Stage(bg, w.gitea(false)); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(w.stage, "gitea", "d1", "f")) != "backup!" {
		t.Error("the backup's")
	}
}

func TestStagingFailsWhenAFileCannotBeFetched(t *testing.T) {
	w := newStageWorld(t)
	put(t, w.backup, "f", "x", 0o644)
	w.lend()
	h := w.srv.Config.Handler
	w.srv.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/file") {
			http.Error(rw, "boom", http.StatusInternalServerError)
			return
		}
		h.ServeHTTP(rw, r)
	})
	if _, err := w.stager().Stage(bg, w.gitea(false)); err == nil || !strings.Contains(err.Error(), "could not be fetched") {
		t.Errorf("%v", err)
	}
}

func TestStagingCatchesAHomeThatWritesMeanwhile(t *testing.T) {
	w := newStageWorld(t)
	put(t, w.backup, "linked", "the same", 0o644)
	put(t, w.home, "linked", "the same", 0o644)
	put(t, w.backup, "fetched", "new", 0o644)
	w.lend()
	// the home's service should be stopped; if it writes a linked file in place while the rest is fetched, the staged copy is not the backup's
	w.onFile = func(string) { os.WriteFile(filepath.Join(w.home, "linked"), []byte("written by the home"), 0o644) }
	if _, err := w.stager().Stage(bg, w.gitea(false)); err == nil || !strings.Contains(err.Error(), "linked") {
		t.Errorf("%v", err)
	}
}
