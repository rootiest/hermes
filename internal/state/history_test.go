// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTheDigestWindows(t *testing.T) {
	ctx := context.Background()
	d, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	for _, r := range []Run{
		{Task: "prune", Mode: "on", Started: at(1), Finished: at(1), Status: StatusOK},     // ok, not the items task: left out
		{Task: "prune", Mode: "on", Started: at(2), Finished: at(2), Status: StatusFailed}, // failed: in
		{Task: "update", Mode: "on", Applied: true, Started: at(3), Finished: at(3), Status: StatusOK,
			Items: []Item{{Kind: "service", ID: "gitea", Reason: "1.25.2 -> 1.25.3", Outcome: ItemDone}}}, // the items task: in, with items
		{Task: "update", Mode: "on", Started: at(200), Finished: at(200), Status: StatusOK}, // after until: out
	} {
		if _, err := d.RecordRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := d.RunsBetween(ctx, at(0), at(100), "update", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].Task != "prune" || runs[0].Status != StatusFailed || runs[1].Task != "update" || len(runs[1].Items) != 1 || runs[1].Items[0].ID != "gitea" {
		t.Fatalf("runs: %+v", runs)
	}
	for _, m := range []NotifyMessage{
		{Created: at(1), Source: "h", Severity: "info", Title: "quiet", Status: NotifyDelivered},
		{Created: at(2), Source: "h", Severity: "warn", Title: "warned", Status: NotifyDelivered},
		{Created: at(3), Source: "h", Severity: "notice", Title: "lost", Status: NotifyExpired},
		{Created: at(4), Source: "h", Severity: "critical", Title: "paged", Status: NotifyDelivered},
		{Created: at(150), Source: "h", Severity: "critical", Title: "later", Status: NotifyDelivered},
	} {
		if _, err := d.RecordNotify(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.NotificationsBetween(ctx, at(0), at(100), []string{"warn", "critical"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, m := range got {
		titles = append(titles, m.Title)
	}
	if strings.Join(titles, ",") != "warned,lost,paged" {
		t.Errorf("notifications: %v", titles)
	}
}
