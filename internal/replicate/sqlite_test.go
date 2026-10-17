// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var bg = context.Background()

const wait = 2 * time.Second

func mkdb(t *testing.T, name string, stmts ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	db, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return p
}

func digest(t *testing.T, p string) *DBDigest {
	t.Helper()
	d, err := Digest(bg, p, wait)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSnapshotIsConsistentCheckedAndRenamedIntoPlace(t *testing.T) {
	src := mkdb(t, "src.db", `PRAGMA journal_mode=WAL`, `CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)`, `INSERT INTO users VALUES (1,'a'),(2,'b')`)
	// A writer is in the middle of a transaction: what it has not committed must not be in the snapshot.
	w, err := sql.Open("sqlite", "file:"+src)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.SetMaxOpenConns(1)
	tx, err := w.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO users VALUES (3,'uncommitted')`); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "snap.db")
	info, err := SnapshotSQLite(bg, src, dst, wait)
	if err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	got := digest(t, dst).Tables["users"]
	if got.Rows != 2 {
		t.Errorf("only committed rows are in the snapshot: %d rows", got.Rows)
	}
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	if info.Bytes != int64(len(b)) || info.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("info %+v does not describe the file (%d bytes)", info, len(b))
	}
	if _, err := os.Stat(dst + ".tmp"); err == nil {
		t.Error("the temporary file is gone after a good snapshot")
	}
	if r := Compare(digest(t, src), digest(t, dst), nil); r.Verdict != Match {
		// the source still has the rolled-back row gone, so it must match
		t.Errorf("a snapshot of a quiet database matches it: %+v", r)
	}
}

func TestAFailedSnapshotLeavesTheOldOneAndNoTempFile(t *testing.T) {
	good := mkdb(t, "good.db", `CREATE TABLE t (x)`, `INSERT INTO t VALUES (1)`)
	dst := filepath.Join(t.TempDir(), "snap.db")
	if _, err := SnapshotSQLite(bg, good, dst, wait); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(dst)

	if _, err := SnapshotSQLite(bg, filepath.Join(t.TempDir(), "absent.db"), dst, wait); err == nil {
		t.Error("a missing source is an error")
	}
	bad := filepath.Join(t.TempDir(), "bad.db")
	os.WriteFile(bad, []byte(strings.Repeat("this is not a database ", 200)), 0o600)
	if _, err := SnapshotSQLite(bg, bad, dst, wait); err == nil {
		t.Error("a source that is not a database is an error")
	}
	after, _ := os.ReadFile(dst)
	if string(before) != string(after) {
		t.Error("a failed snapshot must leave the previous one untouched")
	}
	if _, err := os.Stat(dst + ".tmp"); err == nil {
		t.Error("a failed snapshot must not leave its temporary file")
	}
	// A newer snapshot replaces it.
	db, _ := sql.Open("sqlite", "file:"+good)
	db.Exec(`INSERT INTO t VALUES (2)`)
	db.Close()
	if _, err := SnapshotSQLite(bg, good, dst, wait); err != nil {
		t.Fatal(err)
	}
	if n := digest(t, dst).Tables["t"].Rows; n != 2 {
		t.Errorf("replaced: %d rows", n)
	}
}

func TestAFailureAfterTheTempFileExistsStillCleansUp(t *testing.T) {
	src := mkdb(t, "s.db", `CREATE TABLE t (x)`)
	dst := filepath.Join(t.TempDir(), "snap.db")
	if err := os.MkdirAll(filepath.Join(dst, "occupied"), 0o755); err != nil { // the rename onto a non-empty directory fails
		t.Fatal(err)
	}
	if _, err := SnapshotSQLite(bg, src, dst, wait); err == nil {
		t.Fatal("the rename cannot succeed")
	}
	if _, err := os.Stat(dst + ".tmp"); err == nil {
		t.Error("the temporary file is removed when the rename fails")
	}
}

func TestTheSourceIsOpenedReadOnly(t *testing.T) {
	src := mkdb(t, "s.db", `CREATE TABLE t (x)`)
	db, err := openRO(src, wait)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE intruder (y)`); err == nil {
		t.Error("a snapshot's connection must not be able to write to the source")
	}
	if _, err := db.Exec(`INSERT INTO t VALUES (1)`); err == nil {
		t.Error("nor insert")
	}
}

func TestAStaleTempFileDoesNotBreakTheNextSnapshot(t *testing.T) {
	src := mkdb(t, "s.db", `CREATE TABLE t (x)`)
	dst := filepath.Join(t.TempDir(), "snap.db")
	os.WriteFile(dst+".tmp", []byte("left by a crashed run"), 0o600)
	if _, err := SnapshotSQLite(bg, src, dst, wait); err != nil {
		t.Errorf("a leftover .tmp is removed first: %v", err)
	}
}

func TestDigestIgnoresRowOrderAndSeesEveryRealChange(t *testing.T) {
	schema := `CREATE TABLE t (id INTEGER, v)`
	a := digest(t, mkdb(t, "a.db", schema, `INSERT INTO t VALUES (1,'x'),(2,'y'),(3,'z')`))
	same := digest(t, mkdb(t, "b.db", schema, `INSERT INTO t VALUES (3,'z'),(1,'x'),(2,'y')`))
	if r := Compare(a, same, nil); r.Verdict != Match {
		t.Errorf("the same rows in another order: %+v", r)
	}
	for name, rows := range map[string]string{
		"a changed value":  `INSERT INTO t VALUES (1,'x'),(2,'y'),(3,'CHANGED')`,
		"a missing row":    `INSERT INTO t VALUES (1,'x'),(2,'y')`,
		"an extra row":     `INSERT INTO t VALUES (1,'x'),(2,'y'),(3,'z'),(4,'w')`,
		"a duplicated row": `INSERT INTO t VALUES (1,'x'),(2,'y'),(3,'z'),(3,'z')`,
		"a swapped pair":   `INSERT INTO t VALUES (1,'y'),(2,'x'),(3,'z')`,
	} {
		other := digest(t, mkdb(t, name+".db", schema, rows))
		if r := Compare(a, other, nil); r.Verdict != Mismatch || len(r.Diffs) != 1 || r.Diffs[0].Table != "t" || r.Diffs[0].Kind != "rows" {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

func TestDigestKeepsSqlitesTypesApart(t *testing.T) {
	mk := func(name, val string) *DBDigest {
		return digest(t, mkdb(t, name+".db", `CREATE TABLE t (v)`, `INSERT INTO t VALUES (`+val+`)`))
	}
	vals := map[string]string{"int": "1", "real": "1.0", "text": "'1'", "null": "NULL", "empty": "''", "blob": "X'31'", "textblob": "'1 '",
		"int with the bits of 1.0": "4607182418800017408"} // the same eight bytes as the real 1.0: only the type tag tells them apart
	digests := map[string]*DBDigest{}
	for n, v := range vals {
		digests[n] = mk(n, v)
	}
	for a := range vals {
		for b := range vals {
			if a == b {
				continue
			}
			if r := Compare(digests[a], digests[b], nil); r.Verdict != Mismatch {
				t.Errorf("%s and %s must differ: %+v", a, b, r)
			}
		}
	}
}

func TestDigestHandlesOddTablesAndSkipsInternalOnes(t *testing.T) {
	p := mkdb(t, "odd.db",
		`CREATE TABLE "we""ird name" (k TEXT PRIMARY KEY, v) WITHOUT ROWID`,
		`INSERT INTO "we""ird name" VALUES ('a',1),('b',2)`,
		`CREATE TABLE seq (id INTEGER PRIMARY KEY AUTOINCREMENT, x)`,
		`INSERT INTO seq (x) VALUES ('q')`,
		`CREATE INDEX seq_x ON seq (x)`,
		`PRAGMA user_version = 7`)
	d := digest(t, p)
	if d.Tables[`we"ird name`].Rows != 2 || d.Tables["seq"].Rows != 1 {
		t.Errorf("tables: %+v", d.Tables)
	}
	if d.UserVersion != 7 {
		t.Errorf("user_version: %d", d.UserVersion)
	}
	if _, ok := d.Tables["sqlite_sequence"]; ok {
		t.Error("sqlite's own tables are not part of the digest")
	}
	if _, ok := d.Schema["seq_x"]; !ok {
		t.Error("indexes are part of the schema")
	}
}

func TestVirtualTablesAreSkippedAndTheirBackingTablesCompared(t *testing.T) {
	p := mkdb(t, "fts.db", `CREATE TABLE docs (id INTEGER PRIMARY KEY, body TEXT)`)
	db, _ := sql.Open("sqlite", "file:"+p)
	_, err := db.Exec(`CREATE VIRTUAL TABLE search USING fts5(body)`)
	db.Close()
	if err != nil {
		t.Skipf("this SQLite build has no FTS5: %v", err)
	}
	d := digest(t, p)
	if _, ok := d.Skipped["search"]; !ok {
		t.Errorf("the virtual table itself is skipped: %+v", d.Skipped)
	}
	if _, ok := d.Tables["search"]; ok {
		t.Error("a virtual table is not summarised")
	}
	if _, ok := d.Tables["search_data"]; !ok {
		t.Errorf("its backing tables are: %v", d.Tables)
	}
}

func TestCompareVerdicts(t *testing.T) {
	base := func(extra ...string) *DBDigest {
		stmts := append([]string{`CREATE TABLE users (id INTEGER, n)`, `CREATE TABLE sessions (id INTEGER, tok)`, `INSERT INTO users VALUES (1,'a')`, `INSERT INTO sessions VALUES (1,'t1')`}, extra...)
		return digest(t, mkdb(t, "x.db", stmts...))
	}
	a := base()
	if r := Compare(a, base(), nil); r.Verdict != Match || len(r.Diffs) != 0 {
		t.Errorf("identical: %+v", r)
	}
	// Only a volatile table differs.
	vol := base(`INSERT INTO sessions VALUES (2,'t2')`)
	if r := Compare(a, vol, []string{"sessions"}); r.Verdict != Explained || len(r.Diffs) != 1 || r.Diffs[0].Table != "sessions" {
		t.Errorf("explained: %+v", r)
	}
	if r := Compare(a, vol, nil); r.Verdict != Mismatch {
		t.Errorf("the same difference without the volatile list is a mismatch: %+v", r)
	}
	if r := Compare(a, vol, []string{"users"}); r.Verdict != Mismatch {
		t.Errorf("volatile names another table: %+v", r)
	}
	// A real table differs as well: mismatch even though one volatile table differs too.
	both := base(`INSERT INTO sessions VALUES (2,'t2')`, `INSERT INTO users VALUES (2,'b')`)
	if r := Compare(a, both, []string{"sessions"}); r.Verdict != Mismatch || len(r.Diffs) != 2 {
		t.Errorf("a real difference beside a volatile one: %+v", r)
	}
	// The schema is never volatile.
	alt := base(`ALTER TABLE sessions ADD COLUMN extra`)
	if r := Compare(a, alt, []string{"sessions"}); r.Verdict != Mismatch {
		t.Errorf("a schema difference in a volatile table: %+v", r)
	}
	// Missing and extra objects.
	more := base(`CREATE TABLE audit (x)`)
	if r := Compare(a, more, []string{"audit"}); r.Verdict != Mismatch || r.Diffs[0].Kind != "extra" {
		t.Errorf("extra: %+v", r)
	}
	if r := Compare(more, a, nil); r.Verdict != Mismatch || r.Diffs[0].Kind != "missing" {
		t.Errorf("missing: %+v", r)
	}
	// Indexes and user_version.
	idx := base(`CREATE INDEX users_n ON users (n)`)
	if r := Compare(a, idx, nil); r.Verdict != Mismatch {
		t.Errorf("an index: %+v", r)
	}
	ver := base(`PRAGMA user_version = 3`)
	if r := Compare(a, ver, nil); r.Verdict != Mismatch || r.Diffs[0].Table != "(database)" {
		t.Errorf("user_version: %+v", r)
	}
}
