// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const drillManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: docker/standby/PROMOTED}
cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}
failover_groups:
  a: {home: atlas, backups: [heracles], check: {url: "https://git.example.dev/", pool: f15a7c0dc359306842f7b06d06e9638c}}
  d:
    home: atlas
    backups: [heracles]
    drill: true
    marker: docker/failover/PROMOTED-DRILL
    receive: {}
    failback: {verify: [{url: "https://drill.example.dev/", status: 200}]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}
`

func drillFiles(t *testing.T) (manifestPath, home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	manifestPath = filepath.Join(home, "manifest.yaml")
	if err := os.WriteFile(manifestPath, []byte(drillManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return manifestPath, home
}

func drillCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := failoverDrill(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestOnlyTheDeciderThatIsTheFirstBackupRunsADrillGroup(t *testing.T) {
	mp, _ := drillFiles(t)
	m, err := loadManifest(mp)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := drillGroups(m, "heracles"); len(got) != 1 || got[0] != "d" {
		t.Errorf("heracles decides d and runs its plans: %v", got)
	}
	if got := drillGroups(m, "atlas"); len(got) != 0 {
		t.Errorf("atlas is d's home: %v", got)
	}
	// heracles decides (it is the witness) a drill group whose first backup is another host: the plans run on the first backup, so not here
	m.Hosts["iolaus"] = manifest.Host{Tailnet: "100.64.0.3", Role: manifest.RoleWorker}
	d2 := m.FailoverGroups["d"]
	d2.Backups = []string{"iolaus"}
	m.FailoverGroups["d2"] = d2
	if got := drillGroups(m, "heracles"); len(got) != 1 || got[0] != "d" || m.Decider("d2") != "heracles" {
		t.Errorf("only d: %v (d2 decided by %s)", got, m.Decider("d2"))
	}
	// the plans it runs are the real ones, built with this host's lending window and key
	plans := groupPlans{m: m, group: "d", self: "heracles", home: "/h", lender: &replicate.Lender{}}
	b := plans.backup()
	if b.Steps.HTTP == nil || b.Steps.Compose == nil || b.Steps.Health == nil || b.Steps.Root == nil || b.Lender == nil || b.Asker == nil {
		t.Fatalf("real steps: %+v", b)
	}
	if p, err := failback.PromotePlan(b); err != nil || len(p.Steps) != 2 || p.Steps[0].Name != "set the promoted marker docker/failover/PROMOTED-DRILL" {
		t.Errorf("promote: %v %v", p.Names(), err)
	}
	if p, err := failback.FailbackPlan(b); err != nil || !strings.Contains(strings.Join(p.Names(), "\n"), "ask atlas to receive group d's data") {
		t.Errorf("failback: %v %v", p.Names(), err)
	}
	// and what it runs waits for this host's installs (backup alone does not: a repair starts again what serves already)
	seen := errors.New("seen")
	if err := plans.run(t.Context(), func(b failback.Backup) (executor.Plan, error) {
		if b.WaitInstalls == nil {
			t.Error("a promotion that is run waits for the installs")
		}
		return executor.Plan{}, seen
	}); err != seen {
		t.Error(err)
	}
}

func TestDrillModeIsTurnedOnAndOffOnTheDecider(t *testing.T) {
	mp, home := drillFiles(t)
	file := failover.DrillPath(filepath.Join(home, ".local", "share", "hermes"), "d")
	if file != failover.DrillPath(dataDir(), "d") {
		t.Fatalf("the runner and the command use the same file: %s %s", file, failover.DrillPath(dataDir(), "d"))
	}
	if code, _, e := drillCmd(t, "--manifest", mp, "--host", "heracles", "home", "d"); code != 1 || !strings.Contains(e, "start it first") {
		t.Errorf("home before start: %d %s", code, e)
	}
	code, out, e := drillCmd(t, "--manifest", mp, "--host", "heracles", "start", "d")
	if code != 0 || !strings.Contains(out, "drill mode on for group d") {
		t.Fatalf("%d %s %s", code, out, e)
	}
	d, on, err := failover.ReadDrill(file)
	if !on || err != nil || d.Home != failover.DrillDown || d.Until.Sub(time.Now()) < 59*time.Minute || d.Until.Sub(time.Now()) > failover.DrillFor {
		t.Fatalf("down for an hour: %+v %v %v", d, on, err)
	}
	if code, out, _ := drillCmd(t, "--manifest", mp, "--host", "heracles", "home", "d"); code != 0 || !strings.Contains(out, "healthy again") {
		t.Fatalf("%d %s", code, out)
	}
	d2, _, _ := failover.ReadDrill(file)
	if d2.Home != failover.DrillUp || !d2.Until.Equal(d.Until) {
		t.Errorf("up, same end: %+v", d2)
	}
	if code, _, _ := drillCmd(t, "--manifest", mp, "--host", "heracles", "end", "d"); code != 0 {
		t.Fatal(code)
	}
	if _, on, _ := failover.ReadDrill(file); on {
		t.Error("ended")
	}
	if code, _, _ := drillCmd(t, "--manifest", mp, "--host", "heracles", "end", "d"); code != 0 {
		t.Error("ending twice is fine")
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		t.Fatal(err)
	}
	evs, err := db.FailoverEvents(context.Background(), "d", time.Time{}, 0)
	db.Close()
	if err != nil || len(evs) != 1 || evs[0].Kind != "drill" || !strings.HasPrefix(evs[0].Detail, "drill mode ended") {
		t.Fatalf("drill end must record one drill ended event, not twice: %+v %v", evs, err)
	}
	// an expired drill file removed by `drill end` records no event either
	if err := failover.WriteDrill(file, failover.DrillMode{Home: failover.DrillDown, Until: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := drillCmd(t, "--manifest", mp, "--host", "heracles", "end", "d"); code != 0 {
		t.Fatal(code)
	}
	db, _ = state.Open(defaultStatePath())
	evs, _ = db.FailoverEvents(context.Background(), "d", time.Time{}, 0)
	db.Close()
	if len(evs) != 1 {
		t.Fatalf("ending an expired drill must not add a second event: %+v", evs)
	}
	for name, args := range map[string][]string{
		"a real group":    {"--host", "heracles", "start", "a"},
		"not the decider": {"--host", "atlas", "start", "d"},
		"unknown group":   {"--host", "heracles", "start", "zz"},
		"unknown verb":    {"--host", "heracles", "go", "d"},
		"too long":        {"--host", "heracles", "--for", "3h", "start", "d"},
		"no group":        {"--host", "heracles", "start"},
	} {
		if code, _, _ := drillCmd(t, append([]string{"--manifest", mp}, args...)...); code == 0 {
			t.Errorf("%s: refused", name)
		}
	}
	if _, on, _ := failover.ReadDrill(file); on {
		t.Error("nothing refused wrote drill mode")
	}
	if _, _, e := drillCmd(t, "--manifest", mp, "--host", "heracles", "start", "a"); !strings.Contains(e, "takeover a` first") {
		t.Errorf("says why: %s", e)
	}
}

// A drill's start takes the stopped home's last copy before it records the stop (and so before drill mode, and any request): found in group C's
// drill on Atlas (2026-10-26), where Allow came before the next scheduled install and Atlas promoted a copy six minutes behind. A copy that fails
// means no drill: the home is asked to start again, and the stop is recorded only if that fails too, for the live decider to retry.
func TestADrillStartTakesTheHomesLastCopyFirst(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(`
version: 1
hosts:
  prometheus: {tailnet: 100.64.0.3, public: 192.0.2.3, role: worker}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness}
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker}
failover_groups:
  c: {home: prometheus, backups: [heracles, atlas], marker: docker/failover/PROMOTED-C}
services:
  gitea:
    compose: docker/gitea
    home: prometheus
    fallbacks: [heracles, atlas]
    failover: c
    data: [{path: docker/gitea/data/gitea.db, kind: sqlite}]
    replica: {mode: on, install: true, schedule: "every 10m"}
  mcp: {compose: docker/mcp, home: prometheus, fallbacks: [heracles, atlas], failover: c}
`))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var did []string
	do := func(lastErr, startErr error) drillCopy {
		did = nil
		return drillCopy{
			Last:   func(_ context.Context, id string) error { did = append(did, "last "+id); return lastErr },
			Start:  func(context.Context) error { did = append(did, "start the home"); return startErr },
			Record: func() error { did = append(did, "record the stop"); return nil },
		}
	}
	var out, errb bytes.Buffer
	if code := drillLastCopy(ctx, m, "c", "atlas", "drill-q-1", do(nil, nil), &out, &errb); code != 0 || strings.Join(did, "|") != "last gitea|record the stop" {
		t.Errorf("the last copy, then the stop recorded: %d %v %s", code, did, errb.String())
	}
	if !strings.Contains(out.String(), "mcp: no replica installs it here") || !strings.Contains(out.String(), "gitea: the copy here is prometheus's last") {
		t.Errorf("said: %s", out.String())
	}
	if code := drillLastCopy(ctx, m, "c", "atlas", "drill-q-1", do(errors.New("no generation"), nil), &out, &errb); code != 1 || strings.Join(did, "|") != "last gitea|start the home" {
		t.Errorf("a failed copy: no drill, the home started again, nothing recorded: %d %v", code, did)
	}
	if code := drillLastCopy(ctx, m, "c", "atlas", "drill-q-1", do(errors.New("no generation"), errors.New("unreachable")), &out, &errb); code != 1 || strings.Join(did, "|") != "last gitea|start the home|record the stop" {
		t.Errorf("and if the home cannot be started: recorded for the live decider: %d %v", code, did)
	}
}

// planRig is a group's plans on a state database of the test's, and a build of the plan the test gives.
func planRig(t *testing.T) (groupPlans, func(...executor.Step) func(failback.Backup) (executor.Plan, error)) {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m, err := manifest.Parse(strings.NewReader(receiveManifest))
	if err != nil {
		t.Fatal(err)
	}
	return groupPlans{m: m, group: "a", self: "heracles", home: t.TempDir(), runner: &executor.Runner{DB: db}},
		func(steps ...executor.Step) func(failback.Backup) (executor.Plan, error) {
			return func(failback.Backup) (executor.Plan, error) {
				return executor.Plan{Group: "a", Kind: failback.KindFailback, Steps: steps}, nil
			}
		}
}

func TestAPlanCutShortByAStopIsToldApartFromAFailure(t *testing.T) {
	p, build := planRig(t)
	ctx, stop := context.WithCancel(context.Background())
	err := p.run(ctx, build(executor.Step{Name: "start", Do: func(ctx context.Context) error { stop(); return ctx.Err() }}))
	if !errors.Is(err, failover.ErrStopped) {
		t.Errorf("stopped: %v", err)
	}
	if err := p.run(context.Background(), build(executor.Step{Name: "start", Do: func(context.Context) error { return errors.New("no") }})); err == nil || errors.Is(err, failover.ErrStopped) {
		t.Errorf("failed: %v", err)
	}
}

func TestHowAPlanFailedIsToldToThePolicy(t *testing.T) {
	no := func(context.Context) error { return errors.New("no") }
	ok := func(context.Context) error { return nil }
	p, build := planRig(t)
	for name, c := range map[string]struct {
		steps []executor.Step
		want  error
	}{
		"undone":                      {[]executor.Step{{Name: "stop", Do: ok, Undo: ok}, {Name: "ask", Do: no}}, failover.ErrUndone},
		"past the point of no return": {[]executor.Step{{Name: "ask", Do: ok, Commit: true}, {Name: "point", Do: no}}, failover.ErrHomeHasIt},
		"the home began to serve":     {[]executor.Step{{Name: "ask it", Do: func(context.Context) error { return executor.NoReturn(errors.New("no")) }}}, failover.ErrHomeHasIt},
		"its undo failed":             {[]executor.Step{{Name: "stop them", Do: ok, Undo: no}, {Name: "ask", Do: no}}, failover.ErrNotUndone},
	} {
		p.group = strings.ReplaceAll(name, " ", "-")
		err := p.run(context.Background(), func(b failback.Backup) (executor.Plan, error) {
			plan, err := build(c.steps...)(b)
			plan.Group = p.group
			return plan, err
		})
		for _, is := range []error{failover.ErrUndone, failover.ErrHomeHasIt, failover.ErrNotUndone} {
			if errors.Is(err, is) != (is == c.want) {
				t.Errorf("%s: %v, want %v", name, err, c.want)
			}
		}
	}
}
