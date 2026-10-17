// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func mkSQLite(t *testing.T, name string, stmts ...string) string {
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

func TestReplicateSnapshotDigestCompare(t *testing.T) {
	schema := []string{`CREATE TABLE users (id INTEGER, n)`, `CREATE TABLE sessions (id INTEGER, tok)`, `INSERT INTO users VALUES (1,'a')`, `INSERT INTO sessions VALUES (1,'t')`}
	src := mkSQLite(t, "src.db", schema...)
	dst := filepath.Join(t.TempDir(), "snap.db")
	var out, errb bytes.Buffer
	if code := run([]string{"replicate", "snapshot", src, dst}, &out, &errb); code != 0 || !strings.Contains(out.String(), "bytes, sha256") {
		t.Fatalf("snapshot: code %d out %q err %q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run([]string{"replicate", "compare", src, dst}, &out, &errb); code != 0 || strings.TrimSpace(out.String()) != "match" {
		t.Errorf("a snapshot matches its source: code %d out %q", code, out.String())
	}
	// digest, text and JSON
	out.Reset()
	if code := run([]string{"replicate", "digest", dst}, &out, &errb); code != 0 || !strings.Contains(out.String(), "users") || !strings.Contains(out.String(), "1 rows") {
		t.Errorf("digest: code %d out %q", code, out.String())
	}
	out.Reset()
	run([]string{"replicate", "digest", "--json", dst}, &out, &errb)
	var d map[string]any
	if err := json.Unmarshal(out.Bytes(), &d); err != nil || d["Tables"] == nil {
		t.Errorf("digest json: %v %s", err, out.String())
	}
	// A difference only in a volatile table is explained (exit 0); in a real table a mismatch (exit 1).
	vol := mkSQLite(t, "vol.db", append(append([]string{}, schema...), `INSERT INTO sessions VALUES (2,'t2')`)...)
	out.Reset()
	if code := run([]string{"replicate", "compare", "--volatile", "sessions", src, vol}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "explained") {
		t.Errorf("explained: code %d out %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"replicate", "compare", src, vol}, &out, &errb); code != 1 || !strings.HasPrefix(out.String(), "mismatch") || !strings.Contains(out.String(), "sessions") {
		t.Errorf("mismatch: code %d out %q", code, out.String())
	}
	// Failures and usage.
	if code := run([]string{"replicate", "snapshot", filepath.Join(t.TempDir(), "absent.db"), dst}, &out, &errb); code != 1 {
		t.Errorf("a missing source: %d", code)
	}
	if code := run([]string{"replicate", "compare", src}, &out, &errb); code != 2 {
		t.Errorf("one argument to compare: %d", code)
	}
	if code := run([]string{"replicate", "bogus"}, &out, &errb); code != 2 {
		t.Errorf("an unknown subcommand: %d", code)
	}
	if code := run([]string{"replicate"}, &out, &errb); code != 2 {
		t.Errorf("no subcommand: %d", code)
	}
}
