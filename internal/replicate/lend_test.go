// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTheLenderServesTheHomeForTheWindowOnly(t *testing.T) {
	db := mkdb(t, "gitea.db", "CREATE TABLE t (x)", "INSERT INTO t VALUES (1)")
	tree := t.TempDir()
	os.WriteFile(filepath.Join(tree, "a.txt"), []byte("hello"), 0o644)
	bolt := filepath.Join(t.TempDir(), "portainer.db")
	os.WriteFile(bolt, []byte("not sqlite"), 0o600)
	now := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	l := &Lender{Out: t.TempDir(), Now: func() time.Time { return now }}
	ctx := context.Background()
	svcs := []OwnerService{
		{Name: "gitea", Subjects: []Subject{{Name: "d0.db", Src: db}}, Trees: []TreeSubject{{Name: "d1", Root: tree}}},
		{Name: "portainer", Subjects: []Subject{{Name: "d0", Src: bolt, Plain: true}}},
	}
	if l.Allowed("gitea", "atlas") {
		t.Fatal("nothing is lent before the window opens")
	}
	if err := l.Lend(ctx, "atlas", svcs, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if !l.Allowed("gitea", "atlas") || l.Allowed("gitea", "hestia") || l.Allowed("memos", "atlas") {
		t.Error("the home, for the lent services only")
	}
	idx := l.Current("gitea")
	if idx == nil || len(idx.Snapshots) != 1 || idx.Snapshots[0].Name != "d0.db" {
		t.Fatalf("snapshot: %+v", idx)
	}
	f, sn, err := l.Open("gitea", idx.Gen, "d0.db")
	if err != nil || sn.SHA256 == "" {
		t.Fatalf("open: %v", err)
	}
	f.Close()
	p := l.Current("portainer")
	if p == nil || len(p.Snapshots) != 1 || p.Snapshots[0].Bytes != int64(len("not sqlite")) {
		t.Fatalf("a plain copy of a database at rest: %+v", p)
	}
	f, _, err = l.Open("portainer", p.Gen, "d0")
	if b, _ := io.ReadAll(f); err != nil || string(b) != "not sqlite" {
		t.Errorf("plain: %q %v", b, err)
	}
	f.Close()
	if m, err := l.Tree(ctx, "gitea", "d1"); err != nil || len(m.Manifest.Entries) != 1 {
		t.Errorf("tree: %+v %v", m, err)
	}
	if f, _, err := l.OpenTreeFile("gitea", "d1", "a.txt"); err != nil {
		t.Errorf("tree file: %v", err)
	} else {
		f.Close()
	}
	if st := l.Status(); len(st) != 2 || st[0]["to"] != "atlas" {
		t.Errorf("status: %v", st)
	}

	// another host while it is open: refused; the same host: the window is replaced
	if err := l.Lend(ctx, "hestia", svcs, time.Minute); !errors.Is(err, ErrLending) {
		t.Errorf("another host: %v", err)
	}
	if err := l.Lend(ctx, "atlas", svcs, 10*time.Minute); err != nil {
		t.Errorf("the same host again: %v", err)
	}
	// the window ends by itself
	now = now.Add(11 * time.Minute)
	if l.Allowed("gitea", "atlas") || l.Current("gitea") != nil || len(l.Status()) != 0 {
		t.Error("ended")
	}
	if _, err := l.Tree(ctx, "gitea", "d1"); !errors.Is(err, ErrNoSuchTree) {
		t.Errorf("tree after the end: %v", err)
	}
	if _, _, err := l.OpenTreeFile("gitea", "d1", "a.txt"); !errors.Is(err, ErrNoSuchTree) {
		t.Errorf("file after the end: %v", err)
	}
	if _, _, err := l.Open("gitea", "x", "d0.db"); !errors.Is(err, ErrNoSuchSnapshot) {
		t.Errorf("snapshot after the end: %v", err)
	}
	// and once it has ended another host may have one
	if err := l.Lend(ctx, "hestia", svcs, time.Minute); err != nil {
		t.Errorf("after the end: %v", err)
	}
	dir := l.Dir()
	l.Close()
	if _, err := os.Stat(dir); err == nil || l.Dir() != "" || l.Allowed("gitea", "hestia") {
		t.Error("closed: the snapshots are removed")
	}
	l.Close() // twice is fine
}

func TestALendWithABrokenDatabaseIsRefused(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "x.db")
	os.WriteFile(bad, []byte("not a database"), 0o600)
	l := &Lender{Out: t.TempDir()}
	err := l.Lend(context.Background(), "atlas", []OwnerService{{Name: "x", Subjects: []Subject{{Name: "d0.db", Src: bad}}}}, time.Minute)
	if err == nil || l.Allowed("x", "atlas") {
		t.Errorf("half a service is never lent: %v", err)
	}
	err = l.Lend(context.Background(), "atlas", []OwnerService{{Name: "y", Trees: []TreeSubject{{Name: "d0", Root: "/nonexistent/x"}}}}, time.Minute)
	if err == nil || l.Allowed("y", "atlas") {
		t.Errorf("nor a tree that cannot be read: %v", err)
	}
}
