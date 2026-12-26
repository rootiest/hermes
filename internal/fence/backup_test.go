// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package fence

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestDecideBackup(t *testing.T) {
	now := t0
	fresh := BackupFacts{Own: true, Owner: "atlas", Heard: now, Since: now.Add(-5 * time.Minute), Now: now}
	for name, c := range map[string]struct {
		f    func(BackupFacts) BackupFacts
		stop bool
		why  string
	}{
		"atlas's newer promotion holds it": {func(f BackupFacts) BackupFacts { return f }, true, "atlas's promotion is newer"},
		"no promotion here":                {func(f BackupFacts) BackupFacts { f.Own = false; return f }, false, "no promotion of its own"},
		"this host holds it":               {func(f BackupFacts) BackupFacts { f.Owner = "heracles"; return f }, false, "this host holds"},
		"at home":                          {func(f BackupFacts) BackupFacts { f.Owner = "prometheus"; return f }, false, "at home"},
		"atlas not heard lately":           {func(f BackupFacts) BackupFacts { f.Heard = now.Add(-3 * time.Minute); return f }, false, "fail static"},
		"atlas's promotion is new":         {func(f BackupFacts) BackupFacts { f.Since = now.Add(-10 * time.Second); return f }, false, "waiting"},
		"the kill switch":                  {func(f BackupFacts) BackupFacts { f.Killed = true; return f }, false, "kill switch"},
	} {
		d := DecideBackup(c.f(fresh), "heracles", "prometheus", DefaultParams)
		if d.Stop != c.stop || !strings.Contains(d.Why, c.why) {
			t.Errorf("%s: %+v", name, d)
		}
	}
}

// heracles, back after a promotion atlas's newer one superseded: its fence stops its copy, marks its marker superseded, fails the promotion
// plan a crash left running, and says so at critical, once.
func TestABackupsFenceSupersedesItsOlderPromotion(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	now := t0
	marker := filepath.Join(t.TempDir(), "PROMOTED-C")
	os.WriteFile(marker, []byte(now.Add(-20*time.Minute).Format(time.RFC3339)+"\n"), 0o644)
	db.SetPlacement(ctx, state.Placement{Group: "c", Owner: "atlas", Epoch: 3, Since: now.Add(-5 * time.Minute)})
	db.SetGroupMarker(ctx, state.GroupMarker{Group: "c", Host: "atlas", Present: true, Since: now.Add(-10 * time.Minute), Seen: now})
	db.CreatePlan(ctx, state.Plan{ID: "c-promote-1", Group: "c", Kind: "promote", Steps: []string{"a", "b", "c"}, Created: now.Add(-20 * time.Minute)})
	copies := []Copy{{Service: "gitea", Dir: "/h/docker/gitea", Compose: "gitea"}}
	var stopped [][]Copy
	var notes []Note
	said := Said{Marker: false}
	b := &Backup{Ask: func(context.Context, string) (Said, error) { return said, nil }, Group: "c", Self: "heracles", Home: "prometheus", Backups: []string{"heracles", "atlas"}, Mode: ModeDryRun, Params: DefaultParams, DB: db,
		Marker: marker, Copies: func(context.Context) ([]Copy, error) { return copies, nil },
		Stop:   func(_ context.Context, c []Copy) error { stopped = append(stopped, c); copies = nil; return nil },
		Notify: func(n Note) { notes = append(notes, n) }, Now: func() time.Time { return now }}
	// atlas, asked, no longer has its marker: heracles's promotion is not superseded by what was heard before
	b.Mode = ModeOn
	if out, _ := b.Check(ctx); !strings.Contains(out, "atlas says that it does not hold the group") || len(stopped) != 0 {
		t.Fatalf("nothing is stopped: %s", out)
	}
	if c, _ := os.ReadFile(marker); executor.MarkerSuperseded(c) != "" {
		t.Fatalf("nor marked: %q", c)
	}
	said, b.Mode = Said{Marker: true, Copies: CopiesRun}, ModeDryRun
	if out, _ := b.Check(ctx); !strings.HasPrefix(out, "dry run: would stop gitea/gitea") || len(stopped) != 0 {
		t.Fatalf("a dry run changes nothing: %s", out)
	}
	b.Mode = ModeOn
	if out, err := b.Check(ctx); err != nil || out != "stopped gitea/gitea, marker superseded" {
		t.Fatalf("%s %v", out, err)
	}
	c, _ := os.ReadFile(marker)
	if executor.MarkerSuperseded(c) != "atlas" || len(stopped) != 1 || len(notes) != 1 || !strings.Contains(notes[0].Body, "reconcile them") {
		t.Errorf("marker %q, stopped %v, notes %+v", c, stopped, notes)
	}
	if pl, _ := db.GetPlan(ctx, "c-promote-1"); pl.Status != state.PlanFailed {
		t.Errorf("the plan a crash left running is a person's: %+v", pl)
	}
	if out, _ := b.Check(ctx); !strings.Contains(out, "no promotion of its own") || len(notes) != 1 {
		t.Errorf("once only: %s, %d notes", out, len(notes))
	}
}
