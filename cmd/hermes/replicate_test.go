// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"time"

	"bytes"
	"database/sql"
	"encoding/json"
	"git.rootiest.dev/rootiest/hermes/internal/state"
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

func putFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReplicateManifestAndTrees(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, root := range []string{a, b} {
		putFile(t, root, "repos/x/HEAD", "ref")
		putFile(t, root, "keep", "k")
		putFile(t, root, "queues/q", "q")
	}
	putFile(t, a, "bundle.tar.gz", "big")
	var out, errb bytes.Buffer
	if code := run([]string{"replicate", "manifest", "--exclude", "queues", "--exclude", "*.tar.gz", a}, &out, &errb); code != 0 || !strings.Contains(out.String(), "2 files (4 bytes), 2 directories, 0 symlinks, 0 skipped") {
		t.Errorf("manifest with two excludes: code %d out %q err %q", code, out.String(), errb.String())
	}
	out.Reset()
	run([]string{"replicate", "manifest", "--json", "--no-hash", a}, &out, &errb)
	var m struct{ Entries []map[string]any }
	if err := json.Unmarshal(out.Bytes(), &m); err != nil || len(m.Entries) == 0 {
		t.Fatalf("json: %v %s", err, out.String())
	}
	for _, e := range m.Entries {
		if e["sha256"] != nil {
			t.Errorf("no hashes with --no-hash: %v", e)
		}
	}
	// trees: the same apart from what the excludes leave out, then a real difference.
	out.Reset()
	if code := run([]string{"replicate", "trees", "--exclude", "*.tar.gz", a, b}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "match") {
		t.Errorf("trees that match: code %d out %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"replicate", "trees", a, b}, &out, &errb); code != 1 || !strings.HasPrefix(out.String(), "mismatch") || !strings.Contains(out.String(), "bundle.tar.gz") {
		t.Errorf("trees that differ: code %d out %q", code, out.String())
	}
	putFile(t, b, "keep", "changed")
	out.Reset()
	if code := run([]string{"replicate", "trees", "--exclude", "*.tar.gz", a, b}, &out, &errb); code != 1 || !strings.Contains(out.String(), "keep") {
		t.Errorf("a changed file: code %d out %q", code, out.String())
	}
	// The excludes apply to both trees: a file only the replica has, but that the excludes name, is not an "extra".
	putFile(t, b, "stray.tar.gz", "ignored on this side too")
	out.Reset()
	if code := run([]string{"replicate", "trees", "--exclude", "*.tar.gz", "--exclude", "keep", a, b}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "match") {
		t.Errorf("excludes on both sides: code %d out %q", code, out.String())
	}
	// A file modified just now is moving when the window says so.
	out.Reset()
	if code := run([]string{"replicate", "trees", "--exclude", "*.tar.gz", "--moving", "1h", a, b}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "explained") || !strings.Contains(out.String(), "moving") {
		t.Errorf("moving: code %d out %q", code, out.String())
	}
	if code := run([]string{"replicate", "manifest", filepath.Join(a, "absent")}, &out, &errb); code != 1 {
		t.Errorf("a missing directory: %d", code)
	}
	if code := run([]string{"replicate", "trees", a}, &out, &errb); code != 2 {
		t.Errorf("one tree: %d", code)
	}
}

func TestReplicateReport(t *testing.T) {
	sp := filepath.Join(t.TempDir(), "state.db")
	var out, errb bytes.Buffer
	if code := run([]string{"replicate", "report", "--state", sp}, &out, &errb); code != 0 || !strings.Contains(out.String(), "no comparisons recorded yet") {
		t.Fatalf("empty: code %d out %q err %q", code, out.String(), errb.String())
	}
	db, err := state.Open(sp)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := 0; i < 10; i++ {
		db.RecordReplicaRun(t.Context(), state.ReplicaRun{Service: "memos", Subject: "memos.db", Kind: "sqlite", Started: now.Add(-time.Duration(9-i) * 24 * time.Hour), Finished: now, Verdict: state.VerdictMatch})
	}
	db.RecordReplicaRun(t.Context(), state.ReplicaRun{Service: "gitea", Subject: "gitea.db", Kind: "sqlite", Started: now.Add(-time.Hour), Finished: now, Verdict: state.VerdictMismatch})
	db.Close()
	out.Reset()
	if code := run([]string{"replicate", "report", "--state", sp}, &out, &errb); code != 0 {
		t.Fatalf("code %d err %q", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "memos") || !strings.Contains(got, "READY") || !strings.Contains(got, "gitea") || !strings.Contains(got, "waiting: the latest comparison is a mismatch") || !strings.Contains(got, "1 of 2 subjects ready") {
		t.Errorf("report:\n%s", got)
	}
	out.Reset()
	run([]string{"replicate", "report", "--state", sp, "--json"}, &out, &errb)
	var ev []map[string]any
	if err := json.Unmarshal(out.Bytes(), &ev); err != nil || len(ev) != 2 {
		t.Errorf("json: %v %s", err, out.String())
	}
	out.Reset()
	run([]string{"replicate", "report", "--state", sp, "--days", "30"}, &out, &errb)
	if strings.Contains(out.String(), "READY") {
		t.Errorf("ten days of clean runs is not a clean month:\n%s", out.String())
	}
}
