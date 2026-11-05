// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTrimBackups(t *testing.T) {
	home := t.TempDir()
	hub := filepath.Join(home, "docker", "hub", ".bak")
	gitea := filepath.Join(home, "docker", "gitea", ".bak")
	for _, d := range []string{hub, gitea, filepath.Join(home, "docker", "nobak"), filepath.Join(home, "docker", ".retired", "old", ".bak")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 12 copies of catalog.json, written newest first so directory order is not time order; 3 of .env; names it cannot date; a folder and a
	// symlink that match the pattern; and gitea with exactly 10.
	for i := 21; i >= 10; i-- {
		write(hub, fmt.Sprintf("catalog.json.202610%02d120000", i))
	}
	for i := 1; i <= 3; i++ {
		write(hub, fmt.Sprintf(".env.2026100%d000000", i))
	}
	write(hub, "catalog.json.bak-heartbeat")
	write(hub, "compose.yaml.20261104-batch1")
	if err := os.Mkdir(filepath.Join(hub, "x.20260101000000"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("catalog.json.20261010120000", filepath.Join(hub, "catalog.json.20200101000000")); err != nil {
		t.Fatal(err)
	}
	for i := 10; i < 20; i++ {
		write(gitea, fmt.Sprintf("app.ini.202610%02d000000", i))
	}
	for i := 10; i < 15; i++ {
		write(filepath.Join(home, "docker", ".retired", "old", ".bak"), fmt.Sprintf("f.202610%02d000000", i))
	}
	names := func(dir string) []string {
		es, _ := os.ReadDir(dir)
		var n []string
		for _, e := range es {
			n = append(n, e.Name())
		}
		return n
	}
	before := names(hub)

	// A dry run says what would go and removes nothing.
	got, err := TrimBackups(home, nil, 10, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []Trimmed{{"hub", "catalog.json.20261010120000"}, {"hub", "catalog.json.20261011120000"}}
	if !slices.Equal(got, want) {
		t.Fatalf("dry run: got %v, want %v", got, want)
	}
	if !slices.Equal(names(hub), before) {
		t.Fatalf("a dry run removed something")
	}

	// The real run removes the two oldest copies of catalog.json and nothing else.
	got, err = TrimBackups(home, nil, 10, false)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("run: got %v, %v; want %v", got, err, want)
	}
	left := names(hub)
	for _, gone := range []string{"catalog.json.20261010120000", "catalog.json.20261011120000"} {
		if slices.Contains(left, gone) {
			t.Errorf("%s was kept", gone)
		}
	}
	for _, kept := range []string{"catalog.json.20261012120000", "catalog.json.20261021120000", ".env.20261001000000", "catalog.json.bak-heartbeat",
		"compose.yaml.20261104-batch1", "x.20260101000000", "catalog.json.20200101000000"} {
		if !slices.Contains(left, kept) {
			t.Errorf("%s was removed", kept)
		}
	}
	if len(names(gitea)) != 10 {
		t.Errorf("gitea had exactly 10 and lost some: %v", names(gitea))
	}
	if n := len(names(filepath.Join(home, "docker", ".retired", "old", ".bak"))); n != 5 {
		t.Errorf("a dot folder under ~/docker is not a project; it lost copies: %d left", n)
	}

	// Again: nothing more to do.
	if got, err = TrimBackups(home, nil, 10, false); err != nil || len(got) != 0 {
		t.Fatalf("second run: %v, %v", got, err)
	}

	// Only the folders given; a smaller keep.
	got, err = TrimBackups(home, []string{filepath.Join(home, "docker", "gitea")}, 8, false)
	if err != nil || len(got) != 2 || got[0].File != "app.ini.20261010000000" || got[1].File != "app.ini.20261011000000" {
		t.Fatalf("dirs and keep 8: %v, %v", got, err)
	}
	if len(names(hub)) != len(left) {
		t.Errorf("a folder that was not given was trimmed")
	}

	if _, err := TrimBackups(home, nil, 0, true); err == nil {
		t.Errorf("keep 0 was accepted")
	}
}
