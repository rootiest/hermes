// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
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

func writeFakeDocker(t *testing.T, binDir, logFile string) {
	t.Helper()
	script := `#!/bin/sh
printf '%s|%s\n' "$PWD" "$*" >> "` + logFile + `"
if [ -n "$DOCKER_FAIL_DIR" ] && [ "$PWD" = "$DOCKER_FAIL_DIR" ] && [ "$1" = "compose" ] && [ "$2" = "up" ]; then
  echo "simulated up failure" >&2
  exit 1
fi
exit 0
`
	p := filepath.Join(binDir, "docker")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readDockerOps(t *testing.T, logFile string) []string {
	t.Helper()
	b, err := os.ReadFile(logFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		if strings.Contains(line, "|compose stop") || strings.Contains(line, "|compose up") {
			out = append(out, line)
		}
	}
	return out
}

func TestGroupActionsPromoteFailbackAndRepairWithFakeDocker(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir)
	logFile := filepath.Join(t.TempDir(), "docker.log")
	writeFakeDocker(t, binDir, logFile)

	for _, dir := range []string{"docker/gitea", "docker/memos", "docker/runner", "docker/failover"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	m, err := manifest.Parse(strings.NewReader(`version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 127.0.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, public: 127.0.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  d:
    home: atlas
    backups: [heracles]
    drill: true
    marker: docker/failover/PROMOTED-DRILL
    promote: {stop: [runner]}
    receive: {}
    failback: {verify: [{url: "https://drill.example.dev/", status: 200}]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: d}
  memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: d}
  runner: {compose: docker/runner, home: heracles}
`))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}

	k, err := hostkey.Generate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var receiveStatus string
	var receiveCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/failover/receive" {
			receiveCalls++
			_ = json.NewEncoder(w).Encode(api.ReceiveStatus{Status: receiveStatus, Error: "home refused"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	oldBase := peerBase
	peerBase = func(manifest.Host) string { return srv.URL }
	defer func() { peerBase = oldBase }()

	eng, err := notify.New(notify.Config{Manifest: m, Self: "heracles", Store: db})
	if err != nil {
		t.Fatal(err)
	}
	lender := &replicate.Lender{Out: filepath.Join(t.TempDir(), "lend")}
	actions := groupActions(m, "d", "heracles", home, eng, lender, db, k, func(failover.Note) string { return string(manifest.SeverityWarn) })
	ctx := context.Background()

	// 1. Promotion through groupActions: stops runner, then starts gitea and memos.
	if err := actions.Promote(ctx); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	wantPromote := []string{
		filepath.Join(home, "docker/runner") + "|compose stop",
		filepath.Join(home, "docker/gitea") + "|compose up -d",
		filepath.Join(home, "docker/memos") + "|compose up -d",
	}
	if got := readDockerOps(t, logFile); strings.Join(got, "\n") != strings.Join(wantPromote, "\n") {
		t.Fatalf("Promote order:\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantPromote, "\n"))
	}
	if _, err := os.Stat(filepath.Join(home, "docker/failover/PROMOTED-DRILL")); err != nil {
		t.Errorf("promoted marker missing: %v", err)
	}

	// 2. Failback through groupActions when home refuses receive: stops copies, then undoes by starting them again.
	_ = os.WriteFile(logFile, nil, 0o644)
	receiveStatus = "refused"
	err = actions.Failback(ctx)
	if !errors.Is(err, failover.ErrUndone) {
		t.Fatalf("Failback refused: got %v, want ErrUndone", err)
	}
	if receiveCalls != 1 {
		t.Errorf("expected 1 receive call, got %d", receiveCalls)
	}
	wantUndo := []string{
		filepath.Join(home, "docker/gitea") + "|compose stop",
		filepath.Join(home, "docker/memos") + "|compose stop",
		filepath.Join(home, "docker/memos") + "|compose up -d",
		filepath.Join(home, "docker/gitea") + "|compose up -d",
	}
	if got := readDockerOps(t, logFile); strings.Join(got, "\n") != strings.Join(wantUndo, "\n") {
		t.Fatalf("Failback undo order:\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantUndo, "\n"))
	}

	// 3. Full failback through groupPlans.run with HTTP check stubbed to a loopback listener.
	_ = os.WriteFile(logFile, nil, 0o644)
	receiveStatus = "done"
	plans := groupPlans{m: m, group: "d", self: "heracles", home: home, lender: lender, sign: hostSigner(k, "heracles"),
		runner: &executor.Runner{DB: db}}
	err = plans.run(ctx, func(b failback.Backup) (executor.Plan, error) {
		if b.WaitInstalls == nil {
			t.Error("the plan would not wait for a standby copy that is still being installed")
		}
		b.Steps.HTTP = func(context.Context, string, string) (int, error) { return http.StatusOK, nil }
		return failback.FailbackPlan(b)
	})
	if err != nil {
		t.Fatalf("full Failback via groupPlans.run: %v", err)
	}
	wantFailback := []string{
		filepath.Join(home, "docker/gitea") + "|compose stop",
		filepath.Join(home, "docker/memos") + "|compose stop",
		filepath.Join(home, "docker/runner") + "|compose up -d",
	}
	if got := readDockerOps(t, logFile); strings.Join(got, "\n") != strings.Join(wantFailback, "\n") {
		t.Fatalf("Full failback order:\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantFailback, "\n"))
	}
	if _, err := os.Stat(filepath.Join(home, "docker/failover/PROMOTED-DRILL")); !os.IsNotExist(err) {
		t.Errorf("promoted marker should be cleared after failback: %v", err)
	}

	// 4. Promotion where memos fails to start (after gitea commits): degraded promotion, then repair starts memos.
	db2, err := state.Open(filepath.Join(t.TempDir(), "state2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	eng2, err := notify.New(notify.Config{Manifest: m, Self: "heracles", Store: db2})
	if err != nil {
		t.Fatal(err)
	}
	actions2 := groupActions(m, "d", "heracles", home, eng2, lender, db2, k, func(failover.Note) string { return string(manifest.SeverityWarn) })
	_ = os.WriteFile(logFile, nil, 0o644)
	t.Setenv("DOCKER_FAIL_DIR", filepath.Join(home, "docker/memos"))
	err = actions2.Promote(ctx)
	var deg *failover.DegradedPromotion
	if !errors.As(err, &deg) || len(deg.Failed) != 1 || !strings.Contains(deg.Failed[0], "memos") {
		t.Fatalf("expected DegradedPromotion for memos, got: %v", err)
	}
	_ = os.WriteFile(logFile, nil, 0o644)
	t.Setenv("DOCKER_FAIL_DIR", "")
	rep, err := actions2.Repair(ctx)
	if err != nil || len(rep.Started) != 1 || !strings.Contains(rep.Started[0], "memos") || len(rep.Failed) != 0 {
		t.Fatalf("Repair: %+v, err=%v", rep, err)
	}
	wantRepair := []string{filepath.Join(home, "docker/memos") + "|compose up -d"}
	if got := readDockerOps(t, logFile); strings.Join(got, "\n") != strings.Join(wantRepair, "\n") {
		t.Fatalf("Repair order: got %v, want %v", got, wantRepair)
	}
	// Nothing left to repair.
	if rep2, err := actions2.Repair(ctx); err != nil || len(rep2.Started) != 0 || len(rep2.Failed) != 0 {
		t.Errorf("second Repair should be a no-op: %+v, err=%v", rep2, err)
	}
}
