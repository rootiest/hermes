// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestTheShadowDeletesOldRunsOnceADay(t *testing.T) {
	r := installRig(t)
	kept := func() int {
		t.Helper()
		runs, err := r.db.ReplicaRuns(context.Background(), "gitea", "", time.Unix(0, 0), 100)
		if err != nil {
			t.Fatal(err)
		}
		return len(runs)
	}
	const day = 24 * time.Hour
	for _, ago := range []time.Duration{40 * day, 15 * day, 13 * day, time.Minute} {
		r.run("gitea.db", state.VerdictInstalled, "unchanged", ago)
	}
	if f := r.check(); len(f) != 0 || kept() != 2 {
		t.Fatalf("two weeks are kept: %d runs, %+v", kept(), f)
	}
	r.now = r.now.Add(23 * time.Hour)
	r.run("gitea.db", state.VerdictInstalled, "unchanged", 20*day)
	if r.check(); kept() != 3 {
		t.Errorf("not again within the day: %d runs", kept())
	}
	r.now = r.now.Add(time.Hour)
	if r.check(); kept() != 2 {
		t.Errorf("a day later: %d runs", kept())
	}
	// a longer window keeps what it judges
	r.sh.Window = 30 * day
	r.run("gitea.db", state.VerdictInstalled, "unchanged", 31*day)
	r.now = r.now.Add(day)
	if r.check(); kept() != 3 {
		t.Errorf("a window of 30 days: %d runs", kept())
	}
}
