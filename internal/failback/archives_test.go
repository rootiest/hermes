// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func leaveArchives(t *testing.T, home, group string, names ...string) string {
	t.Helper()
	dir := filepath.Join(ArchiveRoot(home), group)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func inFolder(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// The newest archive by the time in its name is kept, whatever the files' own times; a protected one is kept whatever its age; and nothing but this
// group's archives is touched (hermes #377).
func TestPruneArchivesKeepsTheNewest(t *testing.T) {
	home := t.TempDir()
	const (
		first  = "before-c-receive-c-failback-20261025T235040-08db4b.tgz"
		second = "before-c-receive-c-failback-20261026T022255-525ac5.tgz" // needs a person
		third  = "before-c-receive-c-failback-20261026T130456-3b886d.tgz"
	)
	others := []string{
		"before-c-receive-c-failback-20261001T000000-aaaaaa.tgz.tmp", // an archive never finished
		"before-c-receive-by-hand.tgz",                               // no time: not named as a backup's plan is
		"before-a-receive-a-failback-20261001T000000-aaaaaa.tgz",     // another group's
		"before-the-move.tgz", "install.json",
	}
	dir := leaveArchives(t, home, "c", append([]string{first, second, third}, others...)...)
	for _, d := range []string{"old", "stage", "before-c-receive-c-failback-20261002T000000-bbbbbb.tgz"} { // folders, one named as an archive
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
		others = append(others, d)
	}
	// a copy or a restore can leave the oldest archive with the newest file time
	if err := os.Chtimes(filepath.Join(dir, first), time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneArchives(home, "c", 1, func(id string) bool { return id == "c-receive-c-failback-20261026T022255-525ac5" })
	if err != nil || !slices.Equal(removed, []string{filepath.Join(dir, first)}) {
		t.Errorf("removed %v, %v", removed, err)
	}
	want := append([]string{second, third}, others...)
	slices.Sort(want)
	if got := inFolder(t, dir); !slices.Equal(got, want) {
		t.Errorf("left %v\nwant %v", got, want)
	}
	// again: nothing more to remove; and a group that never received has nothing
	for _, g := range []string{"c", "never"} {
		if removed, err := PruneArchives(home, g, 2, nil); err != nil || removed != nil {
			t.Errorf("%s: %v %v", g, removed, err)
		}
	}
}

// What a receive writes is what the pruning and the listing look for.
func TestAReceivesArchiveIsFound(t *testing.T) {
	home := t.TempDir()
	id, err := ReceiveID("c", "c-failback-20261026T130456-3b886d")
	if err != nil {
		t.Fatal(err)
	}
	leaveArchives(t, home, "c", filepath.Base(Archive(home, "c", id)), "install.json")
	leaveArchives(t, home, "a", "before-a-receive-a-failback-20261022T010203-aabbcc.tgz")
	as, err := ListArchives(home, nil, false)
	if err != nil || len(as) != 2 {
		t.Fatalf("%+v %v", as, err)
	}
	if a := as[1]; a.Dir != "c" || a.Plan != id || a.Key != "c" || !a.Time.Equal(time.Date(2026, 10, 26, 13, 4, 56, 0, time.UTC)) || len(a.Files) != 1 {
		t.Errorf("%+v", a)
	}
	if as, err := ListArchives(home, []string{"a"}, false); err != nil || len(as) != 1 || as[0].Dir != "a" {
		t.Errorf("one group: %+v %v", as, err)
	}
	if _, err := ListArchives(home, []string{"../x"}, false); err == nil {
		t.Error("a path is not a group")
	}
}
