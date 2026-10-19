// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSeedCopiesWhatItMayNotLink(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "s")
	write(t, src, "mine", "linked")
	write(t, src, "theirs", "copied")
	write(t, src, "skip/x", "excluded")
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	os.Chmod(filepath.Join(src, "theirs"), 0o640)
	os.Chtimes(filepath.Join(src, "theirs"), old, old)
	defer func(f func(string, string) error) { linkFile = f }(linkFile)
	linkFile = func(o, n string) error {
		if filepath.Base(o) == "theirs" {
			return os.ErrPermission // protected_hardlinks: another user's file
		}
		return os.Link(o, n)
	}
	var out Staged
	modes, err := seed(bg, src, dst, []string{"skip"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if out.Linked != 1 || out.Copied != 1 {
		t.Errorf("counts: %+v", out)
	}
	a, _ := os.Stat(filepath.Join(dst, "theirs"))
	b, _ := os.Stat(filepath.Join(src, "theirs"))
	if os.SameFile(a, b) || a.Mode().Perm() != 0o640 || !a.ModTime().Equal(old) {
		t.Errorf("a copy, with its mode and time: %v %v", a.Mode().Perm(), a.ModTime())
	}
	if c, _ := os.ReadFile(filepath.Join(dst, "theirs")); string(c) != "copied" {
		t.Errorf("content %q", c)
	}
	if _, err := os.Lstat(filepath.Join(dst, "skip")); err == nil {
		t.Error("excluded")
	}
	if _, ok := modes[""]; !ok {
		t.Error("the root's mode is kept")
	}
}

func TestSameTreeNamesTheDifference(t *testing.T) {
	f := func(p, sha string, mode os.FileMode) Entry {
		return Entry{Path: p, Type: "file", Size: 1, SHA256: sha, Mode: mode}
	}
	want := &Manifest{Entries: []Entry{f("a", "1", 0o644), f("b", "2", 0o644)}}
	cases := []struct {
		name   string
		mine   []Entry
		ignore bool
		ok     bool
	}{
		{"same", []Entry{f("a", "1", 0o644), f("b", "2", 0o644)}, false, true},
		{"extra", []Entry{f("a", "1", 0o644), f("b", "2", 0o644), f("c", "3", 0o644)}, false, false},
		{"missing", []Entry{f("a", "1", 0o644)}, false, false},
		{"content", []Entry{f("a", "1", 0o644), f("b", "9", 0o644)}, false, false},
		{"mode", []Entry{f("a", "1", 0o600), f("b", "2", 0o644)}, false, false},
		{"mode ignored", []Entry{f("a", "1", 0o600), f("b", "2", 0o644)}, true, true},
	}
	for _, c := range cases {
		if err := sameTree(&Manifest{Entries: c.mine}, want, c.ignore); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestSeedLeavesOutWhatItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "s")
	write(t, src, "locked", "root's")
	os.Chmod(filepath.Join(src, "locked"), 0o000)
	defer func(f func(string, string) error) { linkFile = f }(linkFile)
	linkFile = func(string, string) error { return os.ErrPermission }
	var out Staged
	if _, err := seed(bg, src, dst, nil, &out); err != nil {
		t.Fatalf("a file it can neither link nor read is fetched, not an error: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "locked")); err == nil || out.Copied != 0 {
		t.Errorf("left out: %+v", out)
	}
}
