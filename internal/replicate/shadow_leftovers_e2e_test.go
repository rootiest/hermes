// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// shadowLeftovers writes what the shadow comparison kept for the world's service: the kept database copy and a tree with a read-only directory in it,
// beside a file that is not Hermes's shadow copy.
func shadowLeftovers(t *testing.T, w *world) (dir string) {
	t.Helper()
	s := w.fb.Services[0]
	dir = filepath.Join(w.fb.Dir, s.Name)
	ro := filepath.Join(dir, "tree-data", "git", "objects")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(ro, "pack"), []byte("old"), 0o444)
	os.Chmod(ro, 0o555)
	os.MkdirAll(filepath.Join(dir, "tree-gone"), 0o700) // a tree that has left the manifest
	os.WriteFile(filepath.Join(dir, s.Subjects[0].Name), []byte("old"), 0o600)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not a shadow copy"), 0o600)
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	return dir
}

func TestInstallingRemovesTheShadowCopiesAndNothingElse(t *testing.T) {
	w, _ := installWorld(t)
	dir := shadowLeftovers(t, w)
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 3 {
		t.Fatalf("the generation is still installed: %d users", n)
	}
	for _, n := range []string{"tree-data", "tree-gone", w.fb.Services[0].Subjects[0].Name} {
		if _, err := os.Stat(filepath.Join(dir, n)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the shadow copy %s is removed: %v", n, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Errorf("a file that is not a shadow copy stays: %v", err)
	}
}

func TestComparingKeepsItsCopies(t *testing.T) {
	w := newWorld(t, manifest.ModeOn) // no install: the shadow comparison still reads its copies
	dir := shadowLeftovers(t, w)
	w.install("S2")
	w.fb.Tick(bg)
	if _, err := os.Stat(filepath.Join(dir, "tree-gone")); err != nil {
		t.Errorf("a comparing service keeps its trees: %v", err)
	}
}
