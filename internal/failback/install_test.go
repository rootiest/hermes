// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestInstallSpecFor(t *testing.T) {
	spec, err := InstallSpecFor(load(t, fleet), "a", "/home/r")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range spec.Entries {
		got = append(got, e.Path)
	}
	if strings.Join(got, " ") != "docker/gitea/data docker/gitea/data/gitea/gitea.db docker/portainer/data docker/portainer/data/portainer.db" {
		t.Fatalf("each service's trees before its databases: %v", got)
	}
	tree, db := spec.Entries[0], spec.Entries[1]
	if !tree.Tree || tree.Staged != ".hermes-failback/a/stage/gitea/d1" || tree.Aside != ".hermes-failback/a/old/gitea/d1" ||
		tree.Rejected != ".hermes-failback/a/rejected/gitea/d1" || len(tree.Excludes) != 2 {
		t.Errorf("tree: %+v", tree)
	}
	if strings.Join(tree.Keep, " ") != "gitea/gitea.db gitea/gitea.db-wal gitea/gitea.db-shm gitea/gitea.db-journal" {
		t.Errorf("the database inside the tree stays set aside: %v", tree.Keep)
	}
	if db.Tree || db.Staged != ".hermes-failback/a/stage/gitea/d0.db" || db.Ref != ".hermes-failback/a/old/gitea/d1/gitea/gitea.db" {
		t.Errorf("a database inside a tree takes the owner of the home's copy in the set-aside tree: %+v", db)
	}
	if p := spec.Entries[3]; p.Ref != ".hermes-failback/a/old/portainer/d1/portainer.db" || strings.Join(spec.Entries[2].Keep, " ") != "portainer.db portainer.db-wal portainer.db-shm portainer.db-journal" {
		t.Errorf("portainer: %+v %+v", p, spec.Entries[2])
	}
	for _, bad := range []string{"/abs/x.db", "../x.db"} { // the manifest refuses them too; the spec does not rely on it
		m, err := manifest.Parse(strings.NewReader(strings.Replace(fleet, "docker/gitea/data/gitea/gitea.db", bad, 1)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := InstallSpecFor(m, "a", "/home/r"); err == nil {
			t.Errorf("%s: a path outside the home directory", bad)
		}
	}
}

func TestInstallSpecOfAStandaloneDatabase(t *testing.T) {
	m := load(t, strings.Replace(fleet, "  memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}",
		"  memos:\n    compose: docker/memos\n    home: atlas\n    fallbacks: [heracles]\n    failover: a\n    data:\n      - {path: docker/memos/db/memos.db, kind: sqlite}", 1))
	spec, err := InstallSpecFor(m, "a", "/home/r")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range spec.Entries {
		if e.Path == "docker/memos/db/memos.db" && e.Ref != e.Aside {
			t.Errorf("its own set-aside copy: %+v", e)
		}
	}
}

// installWorld is Atlas's home directory with gitea's data, its staged copy, and owners the test cannot create.
type installWorld struct {
	t      *testing.T
	home   string
	spec   InstallSpec
	owners map[string]int // by path relative to the home: the uid the home's file has
	chowns map[string]int // what the install chowned, by path relative to the home
	in     *Installer
}

func newInstallWorld(t *testing.T) *installWorld {
	t.Helper()
	w := &installWorld{t: t, home: t.TempDir(), owners: map[string]int{}, chowns: map[string]int{}}
	m := load(t, fleet)
	spec, err := InstallSpecFor(m, "a", w.home)
	if err != nil {
		t.Fatal(err)
	}
	w.spec = InstallSpec{Group: "a", Entries: spec.Entries[:2]} // gitea
	w.in = &Installer{Home: w.home,
		Chown: func(p string, uid, gid int) error { w.chowns[w.rel(p)] = uid; return nil },
		Owner: func(p string) (int, int, fs.FileMode, error) {
			st, err := os.Lstat(p)
			if err != nil {
				return 0, 0, 0, err
			}
			uid, ok := w.owners[w.rel(p)]
			if !ok {
				uid = 1000
			}
			return uid, uid, st.Mode().Perm(), nil
		}}
	// the home's own
	w.file("docker/gitea/data/gitea/conf/app.ini", "the home's")
	w.file("docker/gitea/data/gitea/gitea.db", "the home's database")
	w.file("docker/gitea/data/gitea/gitea.db-wal", "the home's journal")
	w.file("docker/gitea/data/gitea/queues/q", "the home's queue")
	w.file("docker/gitea/data/gone.txt", "not on the backup")
	// staged
	w.file(".hermes-failback/a/stage/gitea/d1/gitea/conf/app.ini", "the backup's")
	w.file(".hermes-failback/a/stage/gitea/d1/gitea/conf/new.ini", "new on the backup")
	w.file(".hermes-failback/a/stage/gitea/d0.db", "the backup's database")
	return w
}

func (w *installWorld) rel(p string) string {
	r, err := filepath.Rel(w.home, p)
	if err != nil {
		w.t.Fatal(err)
	}
	return filepath.ToSlash(r)
}

func (w *installWorld) file(rel, content string) {
	w.t.Helper()
	file(w.t, w.home, rel, content)
}

func (w *installWorld) read(rel string) string {
	b, err := os.ReadFile(filepath.Join(w.home, rel))
	if err != nil {
		return "<none>"
	}
	return string(b)
}

func (w *installWorld) installed() {
	w.t.Helper()
	for rel, want := range map[string]string{
		"docker/gitea/data/gitea/conf/app.ini":                 "the backup's",
		"docker/gitea/data/gitea/conf/new.ini":                 "new on the backup",
		"docker/gitea/data/gitea/gitea.db":                     "the backup's database",
		"docker/gitea/data/gitea/gitea.db-wal":                 "<none>",
		"docker/gitea/data/gitea/queues/q":                     "the home's queue",
		"docker/gitea/data/gone.txt":                           "<none>",
		".hermes-failback/a/old/gitea/d1/gitea/conf/app.ini":   "the home's",
		".hermes-failback/a/old/gitea/d1/gitea/gitea.db":       "the home's database",
		".hermes-failback/a/old/gitea/d1/gitea/gitea.db-wal":   "the home's journal",
		".hermes-failback/a/old/gitea/d1/gitea/queues/q":       "<none>",
		".hermes-failback/a/stage/gitea/d1/gitea/conf/app.ini": "<none>",
	} {
		if got := w.read(rel); got != want {
			w.t.Errorf("%s: %q, want %q", rel, got, want)
		}
	}
}

func (w *installWorld) restored() {
	w.t.Helper()
	for rel, want := range map[string]string{
		"docker/gitea/data/gitea/conf/app.ini": "the home's",
		"docker/gitea/data/gitea/conf/new.ini": "<none>",
		"docker/gitea/data/gitea/gitea.db":     "the home's database",
		"docker/gitea/data/gitea/gitea.db-wal": "the home's journal",
		"docker/gitea/data/gitea/queues/q":     "the home's queue",
		"docker/gitea/data/gone.txt":           "not on the backup",
	} {
		if got := w.read(rel); got != want {
			w.t.Errorf("restored %s: %q, want %q", rel, got, want)
		}
	}
}

func TestInstallSwapsTheStagedDataIn(t *testing.T) {
	w := newInstallWorld(t)
	w.owners[".hermes-failback/a/old/gitea/d1"] = 55                   // the tree's root
	w.owners[".hermes-failback/a/old/gitea/d1/gitea/conf"] = 44        // a directory
	w.owners[".hermes-failback/a/old/gitea/d1/gitea/conf/app.ini"] = 0 // a root-owned file
	w.owners[".hermes-failback/a/old/gitea/d1/gitea/gitea.db"] = 33
	os.Chmod(filepath.Join(w.home, "docker/gitea/data/gitea/gitea.db"), 0o640)
	if err := w.in.Install(w.spec); err != nil {
		t.Fatal(err)
	}
	w.installed()
	for rel, uid := range map[string]int{
		"docker/gitea/data":                    55,
		"docker/gitea/data/gitea/conf":         44,
		"docker/gitea/data/gitea/conf/app.ini": 0,  // the same path's owner
		"docker/gitea/data/gitea/conf/new.ini": 44, // its directory's
		"docker/gitea/data/gitea/gitea.db":     33,
	} {
		if got, ok := w.chowns[rel]; !ok || got != uid {
			t.Errorf("%s owned by %d (%v), want %d", rel, got, ok, uid)
		}
	}
	if _, ok := w.chowns["docker/gitea/data/gitea/queues/q"]; ok {
		t.Error("the home's own excluded files keep their owner")
	}
	if fi, _ := os.Stat(filepath.Join(w.home, "docker/gitea/data/gitea/gitea.db")); fi.Mode().Perm() != 0o640 {
		t.Errorf("the database takes the home's mode: %v", fi.Mode().Perm())
	}
	// again (a resumed plan): nothing changes
	if err := w.in.Install(w.spec); err != nil {
		t.Fatal(err)
	}
	w.installed()

	// restored: the home's own is back, the installed copy rejected
	if err := w.in.Restore(w.spec); err != nil {
		t.Fatal(err)
	}
	w.restored()
	if w.read(".hermes-failback/a/rejected/gitea/d1/gitea/conf/app.ini") != "the backup's" || w.read(".hermes-failback/a/rejected/gitea/d0.db") != "the backup's database" {
		t.Error("the installed copy is rejected, not lost")
	}
	if err := w.in.Restore(w.spec); err != nil {
		t.Fatalf("restoring twice: %v", err)
	}
	w.restored()
	if err := w.in.Install(w.spec); err == nil {
		t.Error("nothing is staged after a restore: an install refuses rather than taking the home's own for an installed copy")
	}
	w.restored()
}

func TestRestoreUndoesOnlyWhatAnInstallBegan(t *testing.T) {
	w := newInstallWorld(t)
	// a home without staged data (the plan failed before staging) and nothing begun: everything stays
	os.RemoveAll(filepath.Join(w.home, ".hermes-failback"))
	if err := w.in.Restore(w.spec); err != nil {
		t.Fatal(err)
	}
	w.restored()
	if w.read(".hermes-failback/a/rejected/gitea/d1/gitea/conf/app.ini") != "<none>" {
		t.Error("the home's own data is never rejected")
	}
}

func TestInstallFinishesAnInstallACrashInterrupted(t *testing.T) {
	w := newInstallWorld(t)
	// the crash: the home's tree was set aside, the staged one not yet in place
	w.file(".hermes-failback/a/old/gitea/d1.installing", "")
	if err := os.Rename(filepath.Join(w.home, "docker/gitea/data"), filepath.Join(w.home, ".hermes-failback/a/old/gitea/d1")); err != nil {
		t.Fatal(err)
	}
	if err := w.in.Install(w.spec); err != nil {
		t.Fatal(err)
	}
	w.installed()
}

func TestRestoreAfterACrashPutsTheHomesBack(t *testing.T) {
	w := newInstallWorld(t)
	w.file(".hermes-failback/a/old/gitea/d1.installing", "")
	os.Rename(filepath.Join(w.home, "docker/gitea/data"), filepath.Join(w.home, ".hermes-failback/a/old/gitea/d1"))
	if err := w.in.Restore(w.spec); err != nil {
		t.Fatal(err)
	}
	w.restored()
	if w.read(".hermes-failback/a/stage/gitea/d1/gitea/conf/app.ini") != "the backup's" {
		t.Error("what was not installed stays staged")
	}
}

func TestRestoreOfNothingInstalledChangesNothing(t *testing.T) {
	w := newInstallWorld(t)
	if err := w.in.Restore(w.spec); err != nil {
		t.Fatal(err)
	}
	w.restored()
	if w.read(".hermes-failback/a/stage/gitea/d0.db") != "the backup's database" {
		t.Error("staged")
	}
}

func TestADatabaseIsSetAsideWithItsJournal(t *testing.T) {
	w := newInstallWorld(t)
	spec := InstallSpec{Entries: []InstallEntry{{Path: "docker/t/t.db", Staged: "s/t.db", Aside: "o/t.db", Rejected: "r/t.db", Ref: "o/t.db"}}}
	w.file("docker/t/t.db", "old")
	w.file("docker/t/t.db-wal", "old journal")
	w.file("docker/t/t.db-shm", "old shm")
	w.file("s/t.db", "new")
	if err := w.in.Install(spec); err != nil {
		t.Fatal(err)
	}
	if w.read("docker/t/t.db") != "new" || w.read("docker/t/t.db-wal") != "<none>" || w.read("docker/t/t.db-shm") != "<none>" || w.read("o/t.db-wal") != "old journal" {
		t.Error("the new database never meets the old one's journal")
	}
	// the service ran a moment (it made a journal) before the plan failed
	w.file("docker/t/t.db-wal", "new journal")
	if err := w.in.Restore(spec); err != nil {
		t.Fatal(err)
	}
	if w.read("docker/t/t.db") != "old" || w.read("docker/t/t.db-wal") != "old journal" || w.read("docker/t/t.db-shm") != "old shm" || w.read("r/t.db-wal") != "new journal" {
		t.Error("restored with its own journal; the new one's goes with it")
	}
}

func TestAHomeWithoutTheDataGetsItAndLosesItOnRestore(t *testing.T) {
	w := newInstallWorld(t)
	os.RemoveAll(filepath.Join(w.home, "docker/gitea"))
	if err := w.in.Install(w.spec); err != nil {
		t.Fatal(err)
	}
	if w.read("docker/gitea/data/gitea/conf/app.ini") != "the backup's" || w.read("docker/gitea/data/gitea/gitea.db") != "the backup's database" {
		t.Error("installed")
	}
	if err := w.in.Restore(w.spec); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(w.home, "docker/gitea/data")); err == nil {
		t.Error("as it was: no data")
	}
}

func TestAnEarlierFailbacksLeftoversAreInTheWayUntilCleared(t *testing.T) {
	w := newInstallWorld(t)
	w.file(".hermes-failback/a/old/gitea/d1/x", "an earlier failback's")
	w.file(".hermes-failback/a/rejected/gitea/d0.db-wal", "an earlier rejected journal")
	if err := w.in.Install(w.spec); err == nil || !strings.Contains(err.Error(), "in the way") {
		t.Fatalf("%v", err)
	}
	w.restored()
	if err := w.in.Clear(w.spec); err != nil {
		t.Fatal(err)
	}
	if w.read(".hermes-failback/a/old/gitea/d1/x") != "<none>" || w.read(".hermes-failback/a/rejected/gitea/d0.db-wal") != "<none>" {
		t.Error("cleared")
	}
	if err := w.in.Install(w.spec); err != nil {
		t.Fatal(err)
	}
	w.installed()
}

func TestClearRemovesWhatWasSetAsideForAServiceThatLeftTheGroup(t *testing.T) {
	w := newInstallWorld(t)
	w.file(".hermes-failback/a/old/moved-away/d1/x", "set aside before the service left group a")
	w.file(".hermes-failback/a/rejected/moved-away/d0.db", "rejected before it left")
	w.file(".hermes-failback/b/old/other/x", "another group's")
	if err := w.in.Clear(w.spec); err != nil {
		t.Fatal(err)
	}
	if w.read(".hermes-failback/a/old/moved-away/d1/x") != "<none>" || w.read(".hermes-failback/a/rejected/moved-away/d0.db") != "<none>" {
		t.Error("cleared: what no entry of the spec names any more")
	}
	if w.read(".hermes-failback/b/old/other/x") != "another group's" {
		t.Error("another group's leftovers are left alone")
	}
	for _, g := range []string{"", "..", "a/../b", "/abs"} {
		if err := w.in.Clear(InstallSpec{Group: g}); err == nil {
			t.Errorf("group %q: refused", g)
		}
	}
}

func TestInstallRefusesPathsOutsideTheHome(t *testing.T) {
	w := newInstallWorld(t)
	for _, e := range []InstallEntry{
		{Path: "../x", Staged: "s", Aside: "a", Rejected: "r"},
		{Path: "x", Staged: "/etc/s", Aside: "a", Rejected: "r"},
		{Path: "x", Staged: "s", Aside: "a/../../b", Rejected: "r"},
		{Path: "x", Staged: "s", Aside: "a", Rejected: "r", Ref: "../../etc/shadow"},
	} {
		if err := w.in.Install(InstallSpec{Entries: []InstallEntry{e}}); err == nil || !strings.Contains(err.Error(), "under the home") {
			t.Errorf("%+v: %v", e, err)
		}
	}
	if err := w.in.Install(InstallSpec{Entries: []InstallEntry{{Path: "nothing", Staged: "s", Aside: "a", Rejected: "r"}}}); err == nil {
		t.Error("nothing staged and nothing installed")
	}
}

type fakeRoot struct {
	mounts []executor.Mount
	script string
}

func (f *fakeRoot) Run(_ context.Context, m []executor.Mount, s string) error {
	f.mounts, f.script = m, s
	return nil
}

func TestInstallStepRunsHermesAsRootOnTheWrittenSpec(t *testing.T) {
	home := t.TempDir()
	r := &fakeRoot{}
	st := InstallStep(r, "/opt/hermes", load(t, fleet), "a", home)
	if err := st.Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.script != "/hermes failover install-root --home /h --spec '/h/.hermes-failback/a/install.json'" {
		t.Errorf("script: %s", r.script)
	}
	if len(r.mounts) != 2 || r.mounts[0] != (executor.Mount{Host: home, Container: "/h"}) || r.mounts[1] != (executor.Mount{Host: "/opt/hermes", Container: "/hermes", ReadOnly: true}) {
		t.Errorf("one mount for the home (every move a rename), the binary read-only: %+v", r.mounts)
	}
	spec, err := ReadInstallSpec(filepath.Join(home, ".hermes-failback/a/install.json"))
	if err != nil || len(spec.Entries) != 4 || spec.Group != "a" {
		t.Errorf("the spec: %+v %v", spec, err)
	}
	if err := st.Undo(context.Background()); err != nil || !strings.HasSuffix(r.script, " --restore") {
		t.Errorf("undo: %s %v", r.script, err)
	}
	if err := ClearStep(r, "/opt/hermes", load(t, fleet), "a", home).Do(context.Background()); err != nil || !strings.HasSuffix(r.script, " --clear") {
		t.Errorf("clear: %s %v", r.script, err)
	}
}

func TestUnder(t *testing.T) {
	for _, c := range []struct {
		dir, p, rel string
		ok          bool
	}{
		{"a/b", "a/b/c/d", "c/d", true},
		{"a/b", "a/b", "", false},
		{"a/b", "a/bc", "", false},
		{"a/b", "a", "", false},
	} {
		if rel, ok := under(c.dir, c.p); rel != c.rel || ok != c.ok {
			t.Errorf("under(%s, %s) = %q %v", c.dir, c.p, rel, ok)
		}
	}
}

func TestATreeInsideATreeIsNotKeptAside(t *testing.T) {
	m := load(t, strings.Replace(fleet, "      - {path: docker/gitea/data, kind: files, exclude: [gitea/gitea.db*, gitea/queues]}",
		"      - {path: docker/gitea/data, kind: files, exclude: [gitea/gitea.db*, gitea/queues, gitea/repos]}\n      - {path: docker/gitea/data/gitea/repos, kind: files}", 1))
	spec, err := InstallSpecFor(m, "a", "/home/r")
	if err != nil {
		t.Fatal(err)
	}
	if k := strings.Join(spec.Entries[0].Keep, " "); strings.Contains(k, "repos") {
		t.Errorf("a tree is installed on its own, not kept aside: %s", k)
	}
}

func TestANewTreeTakesItsParentsOwner(t *testing.T) {
	w := newInstallWorld(t)
	os.RemoveAll(filepath.Join(w.home, "docker/gitea/data"))
	w.owners["docker/gitea"] = 77
	if err := w.in.Install(w.spec); err != nil {
		t.Fatal(err)
	}
	if w.chowns["docker/gitea/data"] != 77 || w.chowns["docker/gitea/data/gitea/conf/app.ini"] != 77 {
		t.Errorf("%v", w.chowns)
	}
}

func TestRestoreAfterAnInstallStoppedByLeftovers(t *testing.T) {
	w := newInstallWorld(t)
	spec := InstallSpec{Entries: []InstallEntry{{Path: "docker/t/t.db", Staged: "s/t.db", Aside: "o/t.db", Rejected: "r/t.db", Ref: "o/t.db"}}}
	w.file("docker/t/t.db", "the home's")
	w.file("o/t.db", "an earlier failback's")
	w.file("s/t.db", "new")
	if err := w.in.Install(spec); err == nil {
		t.Fatal("in the way")
	}
	if err := w.in.Restore(spec); err != nil {
		t.Fatal(err)
	}
	if w.read("docker/t/t.db") != "the home's" || w.read("o/t.db") != "an earlier failback's" {
		t.Errorf("the home's stays: %q %q", w.read("docker/t/t.db"), w.read("o/t.db"))
	}
}

func TestRestoreReplacesAnEarlierRejectedCopy(t *testing.T) {
	w := newInstallWorld(t)
	w.file(".hermes-failback/a/rejected/gitea/d1/old.txt", "rejected by an earlier failback")
	w.file(".hermes-failback/a/rejected/gitea/d0.db", "rejected by an earlier failback")
	if err := w.in.Install(w.spec); err != nil {
		t.Fatal(err)
	}
	if err := w.in.Restore(w.spec); err != nil {
		t.Fatal(err)
	}
	w.restored()
	if w.read(".hermes-failback/a/rejected/gitea/d0.db") != "the backup's database" || w.read(".hermes-failback/a/rejected/gitea/d1/old.txt") != "<none>" {
		t.Error("replaced")
	}
}
