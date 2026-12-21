// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package replicate is Hermes's shadow copier (docs/rollout/replication.md): it takes consistent snapshots of what a standby needs, and says whether two copies match.
// Nothing here writes outside the paths it is given, and nothing stops or starts a container.
package replicate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// openRO opens a SQLite database read-only, waiting out a writer for up to wait (Gitea and Kutt use rollback journals, so a read must wait out a write instead of
// failing, as the bash snapshot does with .timeout 60000).
func openRO(path string, wait time.Duration) (*sql.DB, error) {
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + fmt.Sprintf("?mode=ro&_pragma=busy_timeout(%d)", wait.Milliseconds())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one connection, so every query of a digest sees the same snapshot of a quiet database
	return db, nil
}

// quickCheck runs PRAGMA quick_check on a database file.
func quickCheck(ctx context.Context, path string, wait time.Duration) error {
	db, err := openRO(path, wait)
	if err != nil {
		return err
	}
	defer db.Close()
	var verdict string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&verdict); err != nil {
		return fmt.Errorf("checking it: %w", err)
	}
	if verdict != "ok" {
		return fmt.Errorf("it fails quick_check: %s", verdict)
	}
	return nil
}

// Info describes a snapshot that was written.
type Info struct {
	Bytes  int64
	SHA256 string // of the file, as it will be transferred
}

// SnapshotSQLite writes a consistent copy of the database at src to dst: VACUUM INTO on a read-only connection (one read transaction, so a busy writer cannot
// make it inconsistent), written under a temporary name, checked with PRAGMA quick_check, and renamed over dst only if it is good. A failure leaves dst as it was.
func SnapshotSQLite(ctx context.Context, src, dst string, wait time.Duration) (Info, error) {
	if _, err := os.Stat(src); err != nil {
		return Info{}, err
	}
	tmp := dst + ".tmp"
	os.Remove(tmp)
	fail := func(err error) (Info, error) { os.Remove(tmp); return Info{}, err }

	if err := vacuumInto(ctx, src, tmp, wait); err != nil {
		if !cannotRecoverInPlace(err) {
			return fail(fmt.Errorf("snapshot of %s: %w", src, err))
		}
		// A database in WAL mode whose writer has stopped must be recovered by its next reader, which writes beside it (its -shm): a reader that
		// may not (the database belongs to a container's own user, as Memos's does, and the service is stopped, as for a drill's last copy) is
		// refused, as read-only, or, when there is no -shm to open, as unable to open the file.
		// With no writer the files are still, so a private copy of them is the database, and is recovered and read there.
		if err2 := viaCopy(ctx, src, tmp, filepath.Dir(dst), wait); err2 != nil {
			return fail(fmt.Errorf("snapshot of %s: %w; from a private copy: %w", src, err, err2))
		}
	}
	if err := quickCheck(ctx, tmp, wait); err != nil {
		return fail(fmt.Errorf("the snapshot of %s: %w", src, err))
	}
	f, err := os.Open(tmp)
	if err != nil {
		return fail(err)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	f.Close()
	if err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fail(err)
	}
	return Info{Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// vacuumInto writes a consistent copy of the database at src to dst with VACUUM INTO, on a read-only connection.
func vacuumInto(ctx context.Context, src, dst string, wait time.Duration) error {
	db, err := openRO(src, wait)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `VACUUM INTO ?`, dst)
	return err
}

// cannotRecoverInPlace says whether err is SQLite's SQLITE_READONLY ("attempt to write a readonly database") or SQLITE_CANTOPEN ("unable to open
// database file"), with any extended code: what a reader that may not write beside a database it must recover is told. Asked only of a file
// that exists.
func cannotRecoverInPlace(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && (e.Code()&0xff == 8 || e.Code()&0xff == 14)
}

// viaCopy writes the snapshot of src to dst from a copy of its files (the database and its -wal; the -shm is rebuilt) in a private directory under
// dir, which SQLite may recover. The copy is refused if either file changed while it was taken: a writer is then running, and the copy could be torn.
func viaCopy(ctx context.Context, src, dst, dir string, wait time.Duration) error {
	priv, err := os.MkdirTemp(dir, ".snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(priv)
	cp := filepath.Join(priv, filepath.Base(src))
	for _, suffix := range []string{"", "-wal"} {
		before, err := os.Stat(src + suffix)
		if errors.Is(err, os.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			return err
		}
		if err := copyPrivate(src+suffix, cp+suffix); err != nil {
			return err
		}
		after, err := os.Stat(src + suffix)
		if err != nil {
			return err
		}
		if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return fmt.Errorf("%s changed while it was copied: something writes it", src+suffix)
		}
	}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: cp}).EscapedPath()+fmt.Sprintf("?_pragma=busy_timeout(%d)", wait.Milliseconds()))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `VACUUM INTO ?`, dst)
	return err
}

func copyPrivate(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// TableDigest summarises one table: how many rows, and a hash of its contents that does not depend on row order.
type TableDigest struct {
	Rows int64
	Hash string
}

// DBDigest summarises a database logically: its schema and, per table, its rows. Two snapshots of the same data have the same digest even if the pages differ.
type DBDigest struct {
	UserVersion int64
	Schema      map[string]string      // object name -> hash of its type and SQL
	Tables      map[string]TableDigest // table name -> digest
	Skipped     map[string]string      // table name -> why it was not summarised (a virtual table)
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// rowHasher folds rows into an order-independent hash: each row is hashed on its own and the hashes are added, so the same rows in any order give the same
// result and a changed, added or removed row changes it.
type rowHasher struct {
	n    int64
	a, b uint64
	buf  []byte
}

func le64(v uint64) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return b[:]
}

func (r *rowHasher) add(vals []any) {
	r.buf = r.buf[:0]
	put := func(tag byte, p []byte) {
		r.buf = append(r.buf, tag)
		r.buf = append(r.buf, le64(uint64(len(p)))...)
		r.buf = append(r.buf, p...)
	}
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			put('n', nil)
		case int64:
			put('i', le64(uint64(x)))
		case float64:
			put('f', le64(math.Float64bits(x)))
		case string:
			put('t', []byte(x))
		case []byte:
			put('b', x)
		case bool:
			var b byte
			if x {
				b = 1
			}
			put('i', le64(uint64(b)))
		case time.Time:
			put('t', []byte(x.UTC().Format(time.RFC3339Nano)))
		default:
			put('t', []byte(fmt.Sprint(x)))
		}
	}
	sum := sha256.Sum256(r.buf)
	r.a += binary.LittleEndian.Uint64(sum[0:8])
	r.b += binary.LittleEndian.Uint64(sum[8:16])
	r.n++
}

func (r *rowHasher) digest() TableDigest {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], r.a)
	binary.LittleEndian.PutUint64(b[8:16], r.b)
	return TableDigest{Rows: r.n, Hash: hex.EncodeToString(b[:])}
}

// Digest summarises the database at path. It reads the whole file once; it is meant for snapshots, which nothing is writing.
func Digest(ctx context.Context, path string, wait time.Duration) (*DBDigest, error) {
	return digestWithout(ctx, path, wait, nil)
}

// digestWithout is Digest without the rows of the tables ("usage") and the values of the columns ("user_token.last_access") in ignore. The schema is
// always part of it.
func digestWithout(ctx context.Context, path string, wait time.Duration, ignore []string) (*DBDigest, error) {
	skip := map[string]bool{}
	for _, n := range ignore {
		skip[n] = true
	}
	db, err := openRO(path, wait)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	d := &DBDigest{Schema: map[string]string{}, Tables: map[string]TableDigest{}, Skipped: map[string]string{}}
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&d.UserVersion); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	rows, err := db.QueryContext(ctx, `SELECT type, name, COALESCE(sql, '') FROM sqlite_master WHERE name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	type obj struct{ typ, name, sql string }
	var objs []obj
	for rows.Next() {
		var o obj
		if err := rows.Scan(&o.typ, &o.name, &o.sql); err != nil {
			rows.Close()
			return nil, err
		}
		objs = append(objs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var tables []string
	for _, o := range objs {
		h := sha256.Sum256([]byte(o.typ + "\x00" + o.sql))
		d.Schema[o.name] = hex.EncodeToString(h[:8])
		if o.typ != "table" {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(o.sql)), "CREATE VIRTUAL TABLE") {
			d.Skipped[o.name] = "virtual table (its backing tables are compared)"
			continue
		}
		tables = append(tables, o.name)
	}
	sort.Strings(tables)
	for _, t := range tables {
		if skip[t] {
			continue
		}
		td, err := digestTable(ctx, db, t, skip)
		if err != nil {
			return nil, fmt.Errorf("%s: table %s: %w", path, t, err)
		}
		d.Tables[t] = td
	}
	return d, nil
}

func digestTable(ctx context.Context, db *sql.DB, table string, skip map[string]bool) (TableDigest, error) {
	rows, err := db.QueryContext(ctx, `SELECT * FROM `+quoteIdent(table))
	if err != nil {
		return TableDigest{}, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return TableDigest{}, err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var h rowHasher
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return TableDigest{}, err
		}
		for i, c := range cols {
			if skip[table+"."+c] {
				vals[i] = nil
			}
		}
		h.add(vals)
	}
	return h.digest(), rows.Err()
}

// Verdicts of a comparison.
const (
	Match     = "match"     // the same schema and the same rows everywhere
	Explained = "explained" // they differ only in tables the manifest lists as volatile
	Mismatch  = "mismatch"  // anything else
)

// Diff is one difference between two databases.
type Diff struct {
	Table  string // or the schema object
	Kind   string // schema, missing, extra, rows
	Detail string
}

// Result is what a comparison found.
type Result struct {
	Verdict string
	Diffs   []Diff
}

// Compare says whether b (a replica) matches a (its source or the old copy). Differences in the schema are always a mismatch; differences in the rows of a
// table listed in volatile are explained, in any other table a mismatch.
func Compare(a, b *DBDigest, volatile []string) Result {
	vol := map[string]bool{}
	for _, t := range volatile {
		vol[t] = true
	}
	var diffs []Diff
	mismatch := false
	note := func(d Diff, explained bool) {
		diffs = append(diffs, d)
		if !explained {
			mismatch = true
		}
	}
	if a.UserVersion != b.UserVersion {
		note(Diff{"(database)", "schema", fmt.Sprintf("user_version %d against %d", a.UserVersion, b.UserVersion)}, false)
	}
	names := map[string]bool{}
	for n := range a.Schema {
		names[n] = true
	}
	for n := range b.Schema {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		sa, oka := a.Schema[n]
		sb, okb := b.Schema[n]
		switch {
		case oka && !okb:
			note(Diff{n, "missing", "in the replica"}, false)
		case !oka && okb:
			note(Diff{n, "extra", "only in the replica"}, false)
		case sa != sb:
			note(Diff{n, "schema", "its definition differs"}, false)
		}
	}
	tables := map[string]bool{}
	for n := range a.Tables {
		tables[n] = true
	}
	for n := range b.Tables {
		tables[n] = true
	}
	ts := make([]string, 0, len(tables))
	for n := range tables {
		ts = append(ts, n)
	}
	sort.Strings(ts)
	for _, n := range ts {
		ta, oka := a.Tables[n]
		tb, okb := b.Tables[n]
		if !oka || !okb {
			continue // already reported as missing or extra
		}
		if ta != tb {
			note(Diff{n, "rows", fmt.Sprintf("%d rows against %d, contents differ", ta.Rows, tb.Rows)}, vol[n])
		}
	}
	switch {
	case len(diffs) == 0:
		return Result{Verdict: Match}
	case mismatch:
		return Result{Verdict: Mismatch, Diffs: diffs}
	}
	return Result{Verdict: Explained, Diffs: diffs}
}
