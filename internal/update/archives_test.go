// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func touch(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func left(t *testing.T, dir string) []string {
	t.Helper()
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// The newest updates of a service keep their files; older ones go, both files of each; another service's, a protected plan's, and anything not
// named as an update leaves it are kept.
func TestPruneArchivesKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	touch(t, dir,
		"update-a-memos-20261101T010101.tgz", "update-a-memos-20261101T010101-compose.yaml",
		"update-a-memos-20261110T010101.tgz", // failed: a person needs it
		"update-a-memos-20261113T170252.tgz",
		"update-a-memos-20261120T010101.tgz", "update-a-memos-20261120T010101-compose.yaml",
		"update-a-memos-20261123T024835.tgz", "update-a-memos-20261123T024835-compose.yaml",
		"update-a-memos-x-20261101T010101.tgz", // another service whose name starts the same
		"update-a-vaultwarden-20261113T090638.tgz",
		"notes.txt", "update-a-memos.tgz")
	protect := func(id string) bool { return id == "update-a-memos-20261110T010101" }
	removed, err := PruneArchives(dir, []string{KeyOf("update-a-memos-20261123T024835")}, ArchivesKept, protect)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "update-a-memos-20261101T010101-compose.yaml"), filepath.Join(dir, "update-a-memos-20261101T010101.tgz"),
		filepath.Join(dir, "update-a-memos-20261113T170252.tgz")}
	if !slices.Equal(removed, want) {
		t.Errorf("removed:\n%v\nwant\n%v", removed, want)
	}
	got := left(t, dir)
	for _, keep := range []string{"update-a-memos-20261123T024835.tgz", "update-a-memos-20261123T024835-compose.yaml", "update-a-memos-20261120T010101.tgz",
		"update-a-memos-20261110T010101.tgz", "update-a-memos-x-20261101T010101.tgz", "update-a-vaultwarden-20261113T090638.tgz", "notes.txt", "update-a-memos.tgz"} {
		if !slices.Contains(got, keep) {
			t.Errorf("%s was removed: %v", keep, got)
		}
	}
	// run again: nothing more to remove
	if removed, err := PruneArchives(dir, []string{"update-a-memos"}, ArchivesKept, protect); err != nil || len(removed) != 0 {
		t.Errorf("again: %v %v", removed, err)
	}
}

// A backup's copies from before of the moves it followed are pruned the same way; a missing folder has nothing to remove.
func TestPruneArchivesOfFollowsAndAMissingFolder(t *testing.T) {
	dir := t.TempDir()
	touch(t, dir, "follow-memos-memos-20261101T000000-compose.yaml", "follow-memos-memos-20261110T000000-compose.yaml", "follow-memos-memos-20261123T024852-compose.yaml")
	removed, err := PruneArchives(dir, []string{"follow-memos-memos"}, ArchivesKept, nil)
	if err != nil || len(removed) != 1 || filepath.Base(removed[0]) != "follow-memos-memos-20261101T000000-compose.yaml" {
		t.Errorf("%v %v", removed, err)
	}
	if removed, err := PruneArchives(filepath.Join(dir, "none"), []string{"x"}, 2, nil); err != nil || removed != nil {
		t.Errorf("missing: %v %v", removed, err)
	}
	if KeyOf("update-joplin-joplin-app-20261123T020409") != "update-joplin-joplin-app" || KeyOf("odd") != "odd" {
		t.Error("KeyOf")
	}
}
