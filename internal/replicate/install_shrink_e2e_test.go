// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestATreeThatLostItsFilesIsNotInstalled(t *testing.T) {
	for _, c := range []struct {
		name        string
		files, lost int
		refused     bool
	}{
		{"emptied", 10, 10, true},
		{"its only file gone", 1, 1, true},
		{"most of it", 20, 11, true},
		{"half of it", 20, 10, false},
		{"most of a few files", 12, 9, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := installTreeWorld(t)
			rel := func(i int) string { return fmt.Sprintf("dir/f%02d", i) }
			for i := range c.files {
				w.put(w.src, rel(i), "data", time.Hour)
			}
			w.generation("S2")
			for i := range c.lost {
				os.Remove(filepath.Join(w.src, rel(i)))
			}
			w.generation("S3")
			left, _ := os.ReadDir(filepath.Join(w.old, "dir"))
			r := w.runs()[0]
			if !c.refused {
				if len(left) != c.files-c.lost || r.Verdict != state.VerdictInstalled {
					t.Fatalf("%d files, %+v", len(left), r)
				}
				return
			}
			if len(left) != c.files || r.Verdict != state.VerdictError || !strings.Contains(r.Summary, fmt.Sprintf("lacks %d of the standby's %d files", c.lost, c.files)) ||
				!strings.Contains(r.Summary, "hermes replicate sync svc data --apply --large") {
				t.Fatalf("the standby keeps what it has, and why is recorded: %d files, %+v", len(left), r)
			}
			// nor by hand or by a move, unless it is asked for
			if _, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true}); err == nil {
				t.Error("a plain sync by hand")
			}
			if err := w.fb.InstallNow(bg, "svc", time.Time{}, replicate.TreeOptions{Apply: true, Large: true}); err == nil || !strings.Contains(err.Error(), "lacks") {
				t.Errorf("a move: %v", err)
			}
			if run, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{Apply: true, Large: true, Shrink: true}); err != nil || run.Verdict != state.VerdictInstalled {
				t.Fatalf("asked for: %+v %v", run, err)
			}
			if left, _ := os.ReadDir(filepath.Join(w.old, "dir")); len(left) != c.files-c.lost {
				t.Errorf("installed: %d files", len(left))
			}
		})
	}
}

func TestADatabaseThatLostItsDataIsNotInstalled(t *testing.T) {
	w, _ := installWorld(t)
	w.newGeneration("S2", `CREATE TABLE posts (id INTEGER, body)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1000) INSERT INTO posts SELECT i, hex(randomblob(100)) FROM n`)
	w.fb.Tick(bg)
	before := read(t, w.standby)
	w.newGeneration("S3", `DELETE FROM posts WHERE id > 500`) // a clean-up is installed
	w.fb.Tick(bg)
	half := read(t, w.standby)
	if len(half) >= len(before) {
		t.Fatalf("half of the rows gone: %d bytes, was %d", len(half), len(before))
	}
	w.newGeneration("S4", `DELETE FROM posts`)
	w.fb.Tick(bg)
	if r := w.runs()[0]; read(t, w.standby) != half || r.Verdict != state.VerdictError || !strings.Contains(r.Summary, "hermes replicate sync svc svc.db --apply --large") {
		t.Fatalf("the standby copy stays, and why is recorded: %+v", r)
	}
	if err := w.fb.InstallNow(bg, "svc", time.Time{}, replicate.TreeOptions{Large: true}); err == nil || read(t, w.standby) != half {
		t.Errorf("a move: %v", err)
	}
	if _, err := w.fb.SyncTree(bg, "svc", "svc.db", replicate.TreeOptions{Apply: true}); err == nil {
		t.Error("a plain sync by hand")
	}
	run, err := w.fb.SyncTree(bg, "svc", "svc.db", replicate.TreeOptions{Apply: true, Large: true, Shrink: true})
	if err != nil || run.Verdict != state.VerdictInstalled || users(t, w.standby) != 2 || len(read(t, w.standby)) >= len(half) {
		t.Errorf("asked for: %+v %v", run, err)
	}
}
