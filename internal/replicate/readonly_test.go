// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stoppedWAL leaves, in dir, a database in WAL mode whose writer is gone, then makes dir and its files read-only, as a container's own user's files
// are to Hermes's user. Stopped cleanly (Memos on Atlas, 2026-10-26), the writer checkpointed and removed its -wal and -shm, and a reader must make
// a -wal again; killed, it left its -wal, with rows only there, and no -shm.
func stoppedWAL(t *testing.T, killed bool) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere: the read-only case cannot be made")
	}
	live, dir := t.TempDir(), t.TempDir()
	src := filepath.Join(live, "memos_prod.db")
	db, err := sql.Open("sqlite", "file:"+src+"?_pragma=journal_mode(wal)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	qs := []string{`CREATE TABLE memo (id INTEGER PRIMARY KEY, body TEXT)`, `INSERT INTO memo (body) VALUES ('one'), ('two'), ('three')`}
	files := []string{"", "-wal"}
	if !killed {
		qs, files = append(qs, `PRAGMA wal_checkpoint(TRUNCATE)`), []string{""}
	}
	for _, q := range qs {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range files { // copied while the writer still holds it open
		b, err := os.ReadFile(src + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memos_prod.db"+suffix), b, 0o444); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if fi, _ := os.Stat(filepath.Join(dir, "memos_prod.db-wal")); killed && (fi == nil || fi.Size() == 0) {
		t.Fatal("the -wal should hold the rows")
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	return filepath.Join(dir, "memos_prod.db")
}

func TestASnapshotOfAStoppedDatabaseItCannotWriteBesideIsTakenFromAPrivateCopy(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(map[bool]string{false: "stopped cleanly", true: "killed"}[killed], func(t *testing.T) {
			ctx := context.Background()
			src := stoppedWAL(t, killed)
			out := t.TempDir()
			if err := vacuumInto(ctx, src, filepath.Join(out, "direct.db"), time.Second); err == nil || !cannotRecoverInPlace(err) {
				t.Fatalf("the direct read should be refused (the case this covers): %v", err)
			}
			dst := filepath.Join(out, "memos_prod.db")
			info, err := SnapshotSQLite(ctx, src, dst, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if info.Bytes == 0 || info.SHA256 == "" {
				t.Errorf("info: %+v", info)
			}
			db, err := openRO(dst, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var n int
			var bodies string
			if err := db.QueryRow(`SELECT count(*), group_concat(body, ',') FROM (SELECT body FROM memo ORDER BY id)`).Scan(&n, &bodies); err != nil || n != 3 || bodies != "one,two,three" {
				t.Errorf("every row, those only in the -wal too: %d %q %v", n, bodies, err)
			}
			entries, _ := os.ReadDir(out)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".snapshot-") {
					t.Errorf("the private copy is left behind: %s", e.Name())
				}
			}
		})
	}
}

func TestAPrivateCopyOfADatabaseThatChangesIsRefused(t *testing.T) {
	src := stoppedWAL(t, true)
	os.Chmod(filepath.Dir(src), 0o755)
	os.Chmod(src+"-wal", 0o644)
	// a writer appending as the copy is taken: the -wal grows between the copy's stat and its check
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			f, err := os.OpenFile(src+"-wal", os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return
			}
			f.Write(make([]byte, 4096))
			f.Close()
			time.Sleep(time.Millisecond)
		}
	}()
	var refused bool
	for i := 0; i < 50 && !refused; i++ {
		err := viaCopy(context.Background(), src, filepath.Join(t.TempDir(), "x.db"), t.TempDir(), time.Second)
		refused = err != nil && strings.Contains(err.Error(), "changed while it was copied")
	}
	<-done
	if !refused {
		t.Skip("the writer never overlapped a copy on this machine")
	}
}
