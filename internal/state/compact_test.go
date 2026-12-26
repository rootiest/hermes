// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"os"
	"strings"
	"testing"
)

func TestCompactGivesBackTheSpaceOfDeletedRuns(t *testing.T) {
	d, path := open(t)
	size := func() int64 {
		t.Helper()
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	if _, err := d.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<60000)
		INSERT INTO replica_runs (service, subject, kind, started, finished, verdict, summary) SELECT 'gitea', 'gitea.db', 'sqlite', i, i, 'installed', ? FROM n`, strings.Repeat("x", 200)); err != nil {
		t.Fatal(err)
	}
	if did, err := d.Compact(ctx); err != nil || did {
		t.Fatalf("nothing is free: %v %v", did, err)
	}
	if n, err := d.PruneReplicaRuns(ctx, ts(59000)); err != nil || n != 58999 {
		t.Fatalf("%d %v", n, err)
	}
	d.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	full := size()
	if did, err := d.Compact(ctx); err != nil || !did {
		t.Fatalf("most of it is free: %v %v", did, err)
	}
	if now := size(); now > full/10 {
		t.Errorf("%d bytes, was %d", now, full)
	}
	if runs, err := d.ReplicaRuns(ctx, "gitea", "", ts(0), 5000); err != nil || len(runs) != 1001 || runs[0].Started != ts(60000) {
		t.Errorf("what is kept is as it was: %d %v", len(runs), err)
	}
	if did, err := d.Compact(ctx); err != nil || did {
		t.Errorf("once: %v %v", did, err)
	}
}
