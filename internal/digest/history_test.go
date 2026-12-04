// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package digest

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestCollect(t *testing.T) {
	ctx := context.Background()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	db.RecordRun(ctx, state.Run{Task: "prune", Mode: "on", Started: ago(30), Finished: ago(30), Status: state.StatusTimeout})
	db.RecordNotify(ctx, state.NotifyMessage{Created: ago(20), Source: "atlas/backup", Severity: "warn", Key: "restic", Title: "backup failed",
		Body: strings.Repeat("x", 400), Status: state.NotifyDelivered, SuppressedCount: 3})
	for _, e := range []state.FailoverEvent{{Group: "a", At: ago(10), Kind: "checks", Detail: "ok"}, {Group: "a", At: ago(9), Kind: "ask", Detail: "drill"}} {
		db.RecordFailoverEvent(ctx, e)
	}
	h, err := Collect(ctx, db, "atlas", ago(24*30), now, func(context.Context) []string { return []string{"disk 91% full"} })
	if err != nil {
		t.Fatal(err)
	}
	if !h.Clipped || !h.Since.Equal(now.Add(-MaxWindow)) || !h.Until.Equal(now) {
		t.Errorf("window: %s to %s, clipped %v", h.Since, h.Until, h.Clipped)
	}
	if len(h.Runs) != 1 || h.Runs[0].Status != state.StatusTimeout {
		t.Errorf("runs: %+v", h.Runs)
	}
	if len(h.Notifications) != 1 || h.Notifications[0].SuppressedCount != 3 || len([]rune(h.Notifications[0].Body)) != maxNoteBody+1 {
		t.Errorf("notifications: %+v", h.Notifications)
	}
	if len(h.Failover) != 1 || h.Failover[0].Kind != "ask" {
		t.Errorf("failover: only the events that matter: %+v", h.Failover)
	}
	if len(h.Problems) != 1 {
		t.Errorf("problems: %v", h.Problems)
	}
}
