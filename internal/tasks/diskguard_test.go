// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const (
	gb       = int64(1 << 30)
	runnerD  = "/home/u/docker/act-runner"
	orgD     = "/home/u/docker/act-runner-org"
	caddyD   = "/home/u/docker/caddy"
	runnerID = "runner-prometheus"
)

func ctr(id, name, dir, st string) dockeract.Container {
	return dockeract.Container{ID: id, Name: name, State: st, ImageID: "sha256:" + id, Labels: map[string]string{labelWorkingDir: dir}}
}

type guardRig struct {
	g    *DiskGuard
	f    *dockeract.Fake
	db   *state.DB
	free *int64
	r    *rig
}

func newGuard(t *testing.T, set DiskGuardSettings) *guardRig {
	t.Helper()
	f := &dockeract.Fake{Now: func() time.Time { return now0 }, ContainerList: []dockeract.Container{
		ctr("c1", "act-runner-runner-1", runnerD, "running"),
		ctr("c2", "act-runner-org-runner-1", orgD, "running"), // a different service: not in stop
		ctr("c3", "caddy", caddyD, "running"),
	}}
	g := newRig(t)
	free := 10 * gb
	dg := &DiskGuard{Docker: f, State: g.db, Set: set, Dirs: map[string]string{runnerID: runnerD, "runner-org": orgD}, // two services known to the guard; only one is in Stop
		Statfs: func(string) (int64, error) { return free, nil }, KillSwitch: g.r.KillSwitch, Now: func() time.Time { return now0 }}
	g.r.Entries = []Entry{{Task: dg, Cfg: Config{Mode: manifest.ModeOn, Schedule: cfg("on").Schedule, Timeout: 5 * time.Second, MaxObjects: 20, MaxBytes: 1 << 40}}}
	return &guardRig{g: dg, f: f, db: g.db, free: &free, r: g}
}

func settings() DiskGuardSettings {
	return DiskGuardSettings{Low: 6 * gb, Resume: 8 * gb, Stop: []string{runnerID}}
}

func (r *guardRig) run(t *testing.T) *state.Run {
	t.Helper()
	run, err := r.r.r.Run(bg, "disk-guard", RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (r *guardRig) state(name string) string {
	for _, c := range r.f.ContainerList {
		if c.Name == name {
			return c.State
		}
	}
	return "missing"
}

func TestGuardDoesNothingWhileThereIsRoom(t *testing.T) {
	r := newGuard(t, settings())
	run := r.run(t)
	if run.Status != state.StatusOK || run.Objects != 0 || !strings.Contains(run.Summary, "ok: 10.0 GB free on /var/lib/docker") {
		t.Errorf("%+v", run)
	}
	if lines := r.g.Problems(bg); len(lines) != 0 {
		t.Errorf("no problem lines: %v", lines)
	}
	if len(r.f.Called("StopContainer")) != 0 {
		t.Error("nothing stopped")
	}
}

func TestGuardStopsOnlyTheListedServicesUnderTheLowMark(t *testing.T) {
	r := newGuard(t, settings())
	*r.free = 5 * gb
	run := r.run(t)
	if run.Status != state.StatusOK || run.Objects != 1 {
		t.Fatalf("%+v", run)
	}
	if r.state("act-runner-runner-1") != "exited" || r.state("act-runner-org-runner-1") != "running" || r.state("caddy") != "running" {
		t.Errorf("only the listed service's container is stopped: %v", r.f.Calls)
	}
	got, _ := r.db.GetGuard(bg, "disk-guard")
	if got == nil || len(got.Stopped) != 1 || got.Stopped[0] != "act-runner-runner-1" || got.FreeBytes != 5*gb {
		t.Errorf("the guard remembers it: %+v", got)
	}
	lines := r.g.Problems(bg)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "task disk-guard low: 5.0 GB free on /var/lib/docker (under 6.0 GB); stopped since") ||
		!strings.Contains(lines[0], "act-runner-runner-1") || !strings.Contains(lines[0], "start them when you are ready") {
		t.Errorf("the status page line: %v", lines)
	}
	// Space comes back, but nothing is started: the runner stays stopped and the line says so (manual resume).
	*r.free = 12 * gb
	if run = r.run(t); run.Objects != 0 || r.state("act-runner-runner-1") != "exited" {
		t.Errorf("manual resume: %+v %v", run, r.state("act-runner-runner-1"))
	}
	lines = r.g.Problems(bg)
	if len(lines) != 1 || strings.Contains(lines[0], "low:") || !strings.Contains(lines[0], "stopped since") {
		t.Errorf("still reported while stopped, no longer as low: %v", lines)
	}
}

func TestGuardSurvivesARestartAndForgetsWhatAPersonStarted(t *testing.T) {
	r := newGuard(t, settings())
	*r.free = 5 * gb
	r.run(t)
	// A restart: a new guard on the same database knows it tripped.
	g2 := *r.g
	if lines := g2.Problems(bg); len(lines) != 1 || !strings.Contains(lines[0], "stopped since") {
		t.Errorf("after a restart: %v", lines)
	}
	// A person starts the runner by hand: the guard notices and forgets, instead of ever starting or stopping it again by itself.
	*r.free = 12 * gb
	for i := range r.f.ContainerList {
		if r.f.ContainerList[i].Name == "act-runner-runner-1" {
			r.f.ContainerList[i].State = "running"
		}
	}
	run := r.run(t)
	if run.Objects != 1 || !strings.Contains(run.Items[0].Reason, "running again") {
		t.Fatalf("%+v", run)
	}
	if got, _ := r.db.GetGuard(bg, "disk-guard"); got != nil {
		t.Errorf("forgotten: %+v", got)
	}
	if lines := r.g.Problems(bg); len(lines) != 0 {
		t.Errorf("the line goes away: %v", lines)
	}
}

func TestGuardAutoResumeWithHysteresis(t *testing.T) {
	set := settings()
	set.AutoResume = true
	r := newGuard(t, set)
	*r.free = 5 * gb
	r.run(t)
	for _, free := range []int64{6 * gb, 7 * gb, 8*gb - 1} { // between low and resume: nothing, it must not flap
		*r.free = free
		if run := r.run(t); run.Objects != 0 || r.state("act-runner-runner-1") != "exited" {
			t.Fatalf("at %d GB the guard must wait: %+v", free/gb, run)
		}
	}
	if lines := r.g.Problems(bg); len(lines) != 1 || !strings.Contains(lines[0], "start again at 8.0 GB free") {
		t.Errorf("the line says when it resumes: %v", lines)
	}
	*r.free = 8 * gb
	run := r.run(t)
	if run.Objects != 1 || r.state("act-runner-runner-1") != "running" {
		t.Fatalf("over the resume mark it starts again: %+v %v", run, r.f.Calls)
	}
	if got, _ := r.db.GetGuard(bg, "disk-guard"); got != nil {
		t.Errorf("cleared once everything is back: %+v", got)
	}
	if lines := r.g.Problems(bg); len(lines) != 0 {
		t.Errorf("%v", lines)
	}
}

func TestGuardNeverStartsAServicePausedWhilePromoted(t *testing.T) {
	set := settings()
	set.AutoResume = true
	r := newGuard(t, set)
	r.g.Paused = map[string]bool{runnerID: true}
	promoted := false
	r.g.Promoted = func() bool { return promoted }
	*r.free = 5 * gb
	r.run(t)
	*r.free = 20 * gb
	promoted = true
	if run := r.run(t); run.Objects != 0 || r.state("act-runner-runner-1") != "exited" {
		t.Errorf("a paused-while-promoted service stays stopped: %+v", run)
	}
	promoted = false
	if run := r.run(t); run.Objects != 1 || r.state("act-runner-runner-1") != "running" {
		t.Errorf("and starts once the host is no longer promoted: %+v", run)
	}
}

func TestGuardTriesPruningBeforeStopping(t *testing.T) {
	set := settings()
	set.PruneFirst = true
	r := newGuard(t, set)
	// An engine with two old CI tags; each image removed gives back 1 GiB.
	r.f.ImageList = []dockeract.Image{
		{ID: "sha256:a", Tags: []string{ciRepo + "x-ci:1"}, Size: 1 << 30},
		{ID: "sha256:b", Tags: []string{ciRepo + "y-ci:2"}, Size: 1 << 30},
		{ID: "sha256:k", Tags: []string{ciRepo + "x-ci:latest"}, Size: 1 << 30},
	}
	start := len(r.f.ImageList)
	r.g.Statfs = func(string) (int64, error) { return 4*gb + int64(start-len(r.f.ImageList))*gb*2, nil } // 4 GiB, +2 GiB per image removed
	r.g.Prune = &Prune{Docker: r.f, Set: pruneSet(), Now: func() time.Time { return now0 }}
	r.g.PruneCfg = Config{Mode: manifest.ModeOn, MaxObjects: 200, MaxBytes: 20 << 30}

	run := r.run(t)
	if len(r.f.ImageList) != 1 {
		t.Fatalf("the prune plan ran first: %+v", r.f.ImageList)
	}
	if r.state("act-runner-runner-1") != "running" || run.Items[0].Outcome != state.ItemSkipped || !strings.Contains(run.Items[0].Error, "freed enough: 8.0 GB free after pruning") {
		t.Errorf("stopping was not needed: %+v %v", run.Items, r.f.Calls)
	}
	if got, _ := r.db.GetGuard(bg, "disk-guard"); got != nil {
		t.Errorf("not tripped: %+v", got)
	}

	// Pruning that is not enough still ends in a stop, and the outcome says that it tried.
	r2 := newGuard(t, set)
	r2.f.ImageList = []dockeract.Image{{ID: "sha256:a", Tags: []string{ciRepo + "x-ci:1"}, Size: 1}}
	r2.g.Statfs = func(string) (int64, error) { return 4 * gb, nil }
	r2.g.Prune = &Prune{Docker: r2.f, Set: pruneSet(), Now: func() time.Time { return now0 }}
	r2.g.PruneCfg = Config{Mode: manifest.ModeOn, MaxObjects: 200, MaxBytes: 20 << 30}
	run = r2.run(t)
	if r2.state("act-runner-runner-1") != "exited" || len(r2.f.ImageList) != 0 || run.Items[0].Outcome != state.ItemDone || run.Items[0].Error != "pruned 1 objects first" {
		t.Errorf("%+v %v", run.Items, r2.f.Calls)
	}
}

func TestGuardOnlyPrunesFirstWhenThatIsAllowed(t *testing.T) {
	for name, tweak := range map[string]func(r *guardRig){
		"prune task is in dry-run": func(r *guardRig) { r.g.PruneCfg.Mode = manifest.ModeDryRun },
		"kill switch is on":        func(r *guardRig) { os.WriteFile(r.g.KillSwitch, nil, 0o600) },
		"prune_first is off":       func(r *guardRig) { r.g.Set.PruneFirst = false },
		"no prune task":            func(r *guardRig) { r.g.Prune = nil },
	} {
		set := settings()
		set.PruneFirst = true
		r := newGuard(t, set)
		r.f.ImageList = []dockeract.Image{{ID: "sha256:a", Tags: []string{ciRepo + "x-ci:1"}, Size: 1}}
		r.g.Statfs = func(string) (int64, error) { return 4 * gb, nil }
		r.g.Prune = &Prune{Docker: r.f, Set: pruneSet(), Now: func() time.Time { return now0 }}
		r.g.PruneCfg = Config{Mode: manifest.ModeOn, MaxObjects: 200, MaxBytes: 20 << 30}
		tweak(r)
		// Under the kill switch the runner only plans, so apply by hand through the guard itself.
		plan, err := r.g.Plan(bg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.g.Apply(bg, plan); err != nil {
			t.Fatal(err)
		}
		if len(r.f.ImageList) != 1 {
			t.Errorf("%s: pruning must not run first", name)
		}
		if r.state("act-runner-runner-1") != "exited" {
			t.Errorf("%s: the runner is still stopped", name)
		}
	}
}

func TestGuardRespectsModeAndKillSwitchButStillReports(t *testing.T) {
	r := newGuard(t, settings())
	*r.free = 5 * gb
	r.r.r.Entries[0].Cfg.Mode = manifest.ModeDryRun
	run := r.run(t)
	if run.Applied || r.state("act-runner-runner-1") != "running" || run.Objects != 1 {
		t.Errorf("dry-run plans and does not stop: %+v", run)
	}
	if lines := r.g.Problems(bg); len(lines) != 1 || !strings.HasPrefix(lines[0], "task disk-guard low: 5.0 GB free") {
		t.Errorf("low disk is reported even in dry-run: %v", lines)
	}
	r.r.r.Entries[0].Cfg.Mode = manifest.ModeOn
	os.WriteFile(r.g.KillSwitch, nil, 0o600)
	if run = r.run(t); run.Applied || r.state("act-runner-runner-1") != "running" {
		t.Errorf("the kill switch turns it into a dry-run: %+v", run)
	}
	if len(r.g.Problems(bg)) != 1 {
		t.Error("and it still reports")
	}
	os.Remove(r.g.KillSwitch)
	if run = r.run(t); !run.Applied || r.state("act-runner-runner-1") != "exited" {
		t.Errorf("without it, it stops: %+v", run)
	}
}

func TestGuardFailuresAndOddStates(t *testing.T) {
	// Free space cannot be read: the task fails and a line says so.
	r := newGuard(t, settings())
	r.g.Statfs = func(string) (int64, error) { return 0, errors.New("no such file or directory") }
	if run := r.run(t); run.Status != state.StatusFailed || !strings.Contains(run.Error, "cannot read free space") {
		t.Errorf("%+v", run)
	}
	if lines := r.g.Problems(bg); len(lines) != 1 || !strings.Contains(lines[0], "cannot read free space") {
		t.Errorf("%v", lines)
	}

	// A stop that fails is a failure, and nothing is recorded as stopped.
	r = newGuard(t, settings())
	*r.free = 5 * gb
	r.f.Fail = map[string]error{"StopContainer c1": errors.New("docker said no")}
	run := r.run(t)
	if run.Status != state.StatusFailed || run.Items[0].Outcome != state.ItemFailed {
		t.Errorf("%+v", run)
	}
	if got, _ := r.db.GetGuard(bg, "disk-guard"); got != nil {
		t.Errorf("a failed stop is not remembered: %+v", got)
	}

	// Already stopped: low disk is reported, nothing to stop.
	r = newGuard(t, settings())
	*r.free = 5 * gb
	r.f.ContainerList[0].State = "exited"
	run = r.run(t)
	if run.Objects != 0 || len(r.g.Problems(bg)) != 1 {
		t.Errorf("%+v %v", run, r.g.Problems(bg))
	}

	// Gone between plan and apply.
	r = newGuard(t, settings())
	*r.free = 5 * gb
	plan, _ := r.g.Plan(bg)
	r.f.ContainerList = r.f.ContainerList[1:]
	out, _ := r.g.Apply(bg, plan)
	if out[0].State != state.ItemSkipped || out[0].Err != "already gone" {
		t.Errorf("%+v", out)
	}
}

func TestGuardUsesDockersRootDirAndAnExplicitPath(t *testing.T) {
	var asked []string
	r := newGuard(t, settings())
	r.g.Statfs = func(p string) (int64, error) { asked = append(asked, p); return 10 * gb, nil }
	r.f.Root = "/data/docker"
	r.g.Plan(bg)
	r.g.Set.Path = "/srv"
	r.g.Plan(bg)
	if strings.Join(asked, ",") != "/data/docker,/srv" {
		t.Errorf("asked %v", asked)
	}
}

func TestDiskGuardSettingsAndForHost(t *testing.T) {
	s, err := DiskGuardSettingsFrom(manifest.DiskGuardConfig{Low: "6GiB", Stop: []string{"a"}})
	if err != nil || s.Low != 6*gb || s.Resume != 8*gb || !s.PruneFirst || s.AutoResume {
		t.Errorf("defaults: %+v %v", s, err)
	}
	no := false
	s, _ = DiskGuardSettingsFrom(manifest.DiskGuardConfig{Low: "500MB", Resume: "1GB", AutoResume: true, PruneFirst: &no, Path: "/x"})
	if s.Low != 500e6 || s.Resume != 1e9 || !s.AutoResume || s.PruneFirst || s.Path != "/x" {
		t.Errorf("overrides: %+v", s)
	}

	home := t.TempDir()
	g := newRig(t)
	m := &manifest.Manifest{
		Hosts: map[string]manifest.Host{"a": {PromotedMarker: "docker/failover/PROMOTED", Maintenance: &manifest.Maintenance{
			Prune:     &manifest.PruneConfig{TaskConfig: manifest.TaskConfig{Mode: "on", Schedule: "sun 04:13"}},
			DiskGuard: &manifest.DiskGuardConfig{TaskConfig: manifest.TaskConfig{Mode: "on", Schedule: "every 1m"}, Low: "6GiB", Stop: []string{runnerID}}}}},
		Services: map[string]manifest.Service{runnerID: {Compose: "docker/act-runner", Home: "a", PausedWhenPromoted: true}},
	}
	if _, err := ForHost(m, "a", Deps{Docker: &dockeract.Fake{}, Home: home}); err == nil {
		t.Error("the guard needs the state database")
	}
	entries, err := ForHost(m, "a", Deps{Docker: &dockeract.Fake{}, Home: home, State: g.db, KillSwitch: g.r.KillSwitch})
	if err != nil || len(entries) != 2 {
		t.Fatalf("%v %v", entries, err)
	}
	dg := entries[1].Task.(*DiskGuard)
	if dg.Dirs[runnerID] != filepath.Join(home, "docker/act-runner") || !dg.Paused[runnerID] || dg.Prune == nil || dg.PruneCfg.Mode != manifest.ModeOn {
		t.Errorf("%+v", dg)
	}
	if dg.Promoted() {
		t.Error("no marker file yet")
	}
	os.MkdirAll(filepath.Join(home, "docker", "failover"), 0o755)
	os.WriteFile(filepath.Join(home, "docker", "failover", "PROMOTED"), nil, 0o644)
	if !dg.Promoted() {
		t.Error("the marker exists")
	}
	var _ Problemer = dg
	r := &Runner{State: g.db, Entries: entries}
	*dg = DiskGuard{Docker: dg.Docker, State: g.db, Set: dg.Set, Dirs: dg.Dirs, Statfs: func(string) (int64, error) { return 1 * gb, nil }}
	if lines := r.Problems(bg); len(lines) != 1 || !strings.HasPrefix(lines[0], "task disk-guard low: 1.0 GB free") {
		t.Errorf("Runner.Problems collects the guard's lines: %v", lines)
	}
}
