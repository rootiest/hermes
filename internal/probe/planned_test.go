// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const plannedMan = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  d: {home: atlas, backups: [heracles], drill: true, marker: docker/standby/PROMOTED-DRILL}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  vault: {compose: docker/vault, home: atlas, fallbacks: [heracles], failover: a}
  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}
  other: {compose: docker/other, home: atlas}
`

type plannedEnv struct {
	p   *Planned
	dir string
	now time.Time
}

func newPlannedEnv(t *testing.T, self string) *plannedEnv {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(plannedMan))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e := &plannedEnv{dir: dir, now: time.Date(2026, 10, 23, 0, 30, 0, 0, time.UTC)}
	e.p = &Planned{Manifest: m, Self: self, DataDir: dir, MaintenanceFile: filepath.Join(dir, "maintenance"), DB: db, Now: func() time.Time { return e.now },
		Snapshot: func() *catalog.Snapshot {
			return &catalog.Snapshot{Services: []catalog.Service{
				svc("gitea", "owner", true, ctr("gitea", "always", "running")),
				svc("vault", "owner", true, ctr("vaultwarden", "always", "running"), ctr("vault-db", "always", "running")),
				svc("drill", "owner", true, ctr("drill", "always", "running")),
				svc("other", "owner", true, ctr("other", "always", "running")),
			}}
		}}
	return e
}

func (e *plannedEnv) drill(t *testing.T, group, phase string, until time.Duration) {
	t.Helper()
	if err := failover.WriteDrill(failover.DrillPath(e.dir, group), failover.DrillMode{Home: phase, Until: e.now.Add(until)}); err != nil {
		t.Fatal(err)
	}
}

func (e *plannedEnv) plan(t *testing.T, group, kind string, age time.Duration) string {
	t.Helper()
	id := fmt.Sprintf("%s-%s-%d", group, kind, age)
	if err := e.p.DB.CreatePlan(context.Background(), state.Plan{ID: id, Group: group, Kind: kind, Steps: []string{"a"}, Created: e.now.Add(-age)}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *plannedEnv) lines() []string { return e.p.Lines(context.Background()) }

func TestPlannedPageIsEmptyWhenNothingIsPlanned(t *testing.T) {
	e := newPlannedEnv(t, "heracles")
	if got := e.lines(); len(got) != 0 {
		t.Fatalf("nothing planned: %q", got)
	}
	if got := (&Planned{}).Lines(context.Background()); len(got) != 0 {
		t.Fatalf("a Planned with nothing configured says nothing: %q", got)
	}
}

func TestPlannedWindow(t *testing.T) {
	e := newPlannedEnv(t, "atlas")
	if _, err := maintenance.Open(e.p.MaintenanceFile, e.now, 30*time.Minute, "restarting   docker\n"); err != nil {
		t.Fatal(err)
	}
	want := []string{fmt.Sprintf("window %d restarting docker", e.now.Add(30*time.Minute).Unix())}
	if got := e.lines(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	e.now = e.now.Add(31 * time.Minute)
	if got := e.lines(); len(got) != 0 {
		t.Fatalf("an expired window is left out: %q", got)
	}
	os.WriteFile(e.p.MaintenanceFile, []byte("garbage"), 0o600)
	if got := e.lines(); len(got) != 0 {
		t.Fatalf("an unreadable file fails open: %q", got)
	}
}

func TestPlannedDrillMoveAndScope(t *testing.T) {
	e := newPlannedEnv(t, "heracles") // group a's decider
	e.drill(t, "a", failover.DrillDown, time.Hour)
	until := e.now.Add(time.Hour).Unix()
	want := []string{
		fmt.Sprintf("drill a %d down", until),
		"scope a atlas gitea", "scope a atlas vault-db", "scope a atlas vaultwarden",
		"scope a heracles gitea", "scope a heracles vault-db", "scope a heracles vaultwarden",
	}
	if got := e.lines(); !reflect.DeepEqual(got, want) {
		t.Fatalf("a drill with its scope:\n got %q\nwant %q", got, want)
	}

	// a plan of the group is running: a move, listed for MoveFor from its start
	e.plan(t, "a", "promote", 5*time.Minute)
	moveUntil := e.now.Add(-5*time.Minute + MoveFor).Unix()
	got := e.lines()
	if got[0] != fmt.Sprintf("drill a %d down", until) || got[1] != fmt.Sprintf("move a promote %d", moveUntil) || len(got) != 8 {
		t.Fatalf("drill, then move, then scope: %q", got)
	}

	// phase follows the drill file
	e.drill(t, "a", failover.DrillUp, time.Hour)
	if got := e.lines(); !strings.HasSuffix(got[0], " up") {
		t.Fatalf("phase: %q", got[0])
	}

	// a plan that ran past MoveFor stops counting (a stuck plan must not mute for long), and so does a drill that expired
	e.now = e.now.Add(26 * time.Minute)
	if got := e.lines(); strings.Contains(strings.Join(got, "\n"), "move ") {
		t.Fatalf("a plan older than MoveFor is not listed: %q", got)
	}
	e.now = e.now.Add(time.Hour)
	if got := e.lines(); len(got) != 0 {
		t.Fatalf("an expired drill takes its scope with it: %q", got)
	}
}

func TestPlannedIsOnlyWhatThisHostDecidesAndOnlyInADrill(t *testing.T) {
	// atlas is group a's home, not its decider: it has no drill file, and none is read for a group it does not decide
	e := newPlannedEnv(t, "atlas")
	e.drill(t, "a", failover.DrillDown, time.Hour)
	if got := e.lines(); len(got) != 0 {
		t.Fatalf("only the decider lists the drill: %q", got)
	}

	// a plan with no drill is a real failover or a person's: never listed, so the status page cannot mute it
	h := newPlannedEnv(t, "heracles")
	first := h.plan(t, "a", "promote", time.Minute)
	if got := h.lines(); len(got) != 0 {
		t.Fatalf("a promotion outside a drill is not planned: %q", got)
	}
	if err := h.p.DB.UpdatePlan(context.Background(), first, 1, state.PlanDone, "", h.now); err != nil {
		t.Fatal(err)
	}

	// a finished plan is not a move
	h.drill(t, "a", failover.DrillDown, time.Hour)
	id := h.plan(t, "a", "failback", time.Minute)
	if err := h.p.DB.UpdatePlan(context.Background(), id, 1, state.PlanDone, "", h.now); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(h.lines(), "\n"); strings.Contains(got, "move ") {
		t.Fatalf("a done plan is not a move: %q", got)
	}

	// the drill group is listed like any group
	h.drill(t, "d", failover.DrillDown, time.Hour)
	if got := strings.Join(h.lines(), "\n"); !strings.Contains(got, "drill d ") || !strings.Contains(got, "scope d heracles drill") {
		t.Fatalf("drill group: %q", got)
	}
}

func TestMaintenancePage(t *testing.T) {
	get := func(s *Server) (int, string, string) {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/maintenance", nil))
		return rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String()
	}
	if code, cache, body := get(&Server{}); code != 200 || body != "" || cache != "no-store" {
		t.Fatalf("a host with nothing to say answers an empty page: %d %q %q", code, cache, body)
	}
	s := &Server{Planned: func(context.Context) []string { return []string{"drill a 1 down", "scope a atlas gitea"} }}
	if code, _, body := get(s); code != 200 || body != "drill a 1 down\nscope a atlas gitea\n" {
		t.Fatalf("%d %q", code, body)
	}
}

// A drill's scope covers every backup of the group (docs/rollout/second-backup.md): a later backup's copies are the group's too.
func TestPlannedScopeCoversEveryBackup(t *testing.T) {
	e := newPlannedEnv(t, "heracles")
	y := strings.NewReplacer("  heracles: {tailnet: 100.64.0.2", "  iolaus: {tailnet: 100.64.0.5, role: worker}\n  heracles: {tailnet: 100.64.0.2",
		"a: {home: atlas, backups: [heracles]}", "a: {home: atlas, backups: [heracles, iolaus], marker: docker/failover/PROMOTED-A}",
		"fallbacks: [heracles], failover: a", "fallbacks: [heracles, iolaus], failover: a").Replace(plannedMan)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	e.p.Manifest = m
	e.drill(t, "a", failover.DrillDown, time.Hour)
	var scope []string
	for _, l := range e.lines() {
		if strings.HasPrefix(l, "scope a iolaus ") {
			scope = append(scope, l)
		}
	}
	if want := []string{"scope a iolaus gitea", "scope a iolaus vault-db", "scope a iolaus vaultwarden"}; !reflect.DeepEqual(scope, want) {
		t.Errorf("the second backup's scope: %q", scope)
	}
}
