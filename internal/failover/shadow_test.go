// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestTheShadowRecordsAndNeverActs(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Date(2026, 10, 19, 1, 0, 0, 0, time.UTC)
	obs := Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}
	marker := false
	var logs []string
	s := &Shadow{Group: "a", Config: Config{Home: "Atlas", Backup: "Heracles", What: "Gitea"}, DB: db,
		Observe: func(context.Context) Obs { return obs }, Marker: func() bool { return marker }, Now: func() time.Time { return now },
		Logf: func(f string, a ...any) { logs = append(logs, f) }}
	run := func(mins int) {
		for i := 0; i < mins; i++ {
			if err := s.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Minute)
		}
	}
	run(2)
	obs = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	run(40)
	// a restart keeps the state: a new Shadow on the same database
	s = &Shadow{Group: "a", Config: s.Config, DB: db, Observe: s.Observe, Marker: s.Marker, Now: s.Now, Logf: s.Logf}
	marker = true // the bash watcher promoted too
	run(5)
	events, _ := db.FailoverEvents(ctx, "a", time.Time{}, 0)
	var kinds []string
	for _, e := range events {
		if e.Kind != "log" {
			kinds = append(kinds, e.Kind+":"+e.Detail)
		}
	}
	got := strings.Join(kinds, "\n")
	for _, want := range []string{
		"checks:http=up tailscale=up pool=healthy",
		"marker:the bash watcher has the group at home",
		"checks:http=down tailscale=down pool=unhealthy",
		"ask:would ask: promote (request ",
		"promote:would promote now",
		"notify:would notify: Heracles took over Gitea",
		"marker:the bash watcher has the group promoted",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("events lack %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "checks:"); n != 3 {
		t.Errorf("each change of the checks once, and the checks again at a restart, not every minute: %d\n%s", n, got)
	}
	if strings.Count(got, "promote:would promote now") != 1 {
		t.Errorf("promoted once:\n%s", got)
	}
	// down at minute 2, asked at 5, unanswered (the shadow hears no answers): promoted at 35
	for _, e := range events {
		if e.Kind == "promote" && !e.At.Equal(time.Date(2026, 10, 19, 1, 35, 0, 0, time.UTC)) {
			t.Errorf("promoted at %v", e.At)
		}
	}
	raw, _, _ := db.LoadShadow(ctx, "a")
	if !strings.Contains(string(raw), `"Promoted":true`) {
		t.Errorf("the shadow's own state says promoted: %s", raw)
	}
	if len(logs) == 0 {
		t.Error("it says what it would do in the journal")
	}
}

func TestTheShadowRecordsThePlanItWouldRun(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Date(2026, 10, 19, 1, 0, 0, 0, time.UTC)
	broken := true
	var asked []Kind
	s := &Shadow{Group: "a", Config: Config{Home: "Atlas", Backup: "Heracles", What: "Gitea"}, DB: db,
		Observe: func(context.Context) Obs { return Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy} }, Now: func() time.Time { return now },
		Plan: func(k Kind) (string, error) {
			asked = append(asked, k)
			if broken {
				return "", errors.New("group a has no check")
			}
			return "the promote plan, 2 steps: pin; start", nil
		}}
	for i := 0; i < 36; i++ {
		if err := s.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	events, _ := db.FailoverEvents(ctx, "a", time.Time{}, 0)
	var got []string
	for _, e := range events {
		if e.Kind == "promote" {
			got = append(got, e.Detail)
		}
	}
	if len(got) == 0 || got[0] != "would promote now, but its plan cannot be built: group a has no check" || len(asked) == 0 || asked[0] != KindPromote {
		t.Fatalf("a plan that cannot be built: %q %v", got, asked)
	}
	raw, _, _ := db.LoadShadow(ctx, "a")
	if strings.Contains(string(raw), `"Promoted":true`) {
		t.Error("it fails the promotion, as it would fail a real one")
	}
	broken = false
	now = now.Add(time.Minute)
	if err := s.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	events, _ = db.FailoverEvents(ctx, "a", time.Time{}, 0)
	last := events[len(events)-1]
	for _, e := range events {
		if e.Kind == "promote" {
			last = e
		}
	}
	if last.Detail != "would promote now: the promote plan, 2 steps: pin; start" {
		t.Errorf("then it promotes, with its plan: %q", last.Detail)
	}
	raw, _, _ = db.LoadShadow(ctx, "a")
	if !strings.Contains(string(raw), `"Promoted":true`) {
		t.Errorf("promoted: %s", raw)
	}
}
