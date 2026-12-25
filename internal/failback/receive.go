// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// KindReceive is the home's plan in a failback.
const KindReceive = "receive"

// refRE is what a backup's request may be called by: its own plan's id, as the executor names it (a-failback-20261019T120000-ab12cd).
var refRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,79}$`)

// ReceiveID is the receive plan's id for a backup's request: the same request is always the same plan, so asking again resumes it or reports
// its end.
func ReceiveID(group, ref string) (string, error) {
	if !refRE.MatchString(ref) {
		return "", fmt.Errorf("a request must be named by a plan id, got %q", ref)
	}
	return group + "-" + KindReceive + "-" + ref, nil
}

// The home's plans for a drill of a real group (docs/rollout/failover.md, M4e): stop the group's writers here before the drill, so the home and the promoted
// backup never write at once, and start them again if the drill ends without a failback.
const (
	KindQuiesce   = "quiesce"
	KindUnquiesce = "unquiesce"
)

// QuiesceID is the id of a quiesce or unquiesce plan for a backup's request, as ReceiveID is for a receive.
func QuiesceID(group, kind, ref string) (string, error) {
	if kind != KindQuiesce && kind != KindUnquiesce {
		return "", fmt.Errorf("no such plan kind %q", kind)
	}
	if !refRE.MatchString(ref) {
		return "", fmt.Errorf("a request must be named by a plan id, got %q", ref)
	}
	return group + "-" + kind + "-" + ref, nil
}

// Receive is what a receive plan is built from.
type Receive struct {
	M       *manifest.Manifest
	Group   string
	HomeDir string
	DataDir string // Hermes's (the job pauses)
	Bin     string // Hermes's binary, run as root in the helper container to install
	Steps   *executor.Steps
	Stager  *replicate.Stager // its From is the backup's API
	// How a service started first is waited for, and how long a job pause lasts at most (default 20 tries 3 s apart, as the scripts; 2 h).
	HealthTries int
	HealthEvery time.Duration
	PauseMax    time.Duration
}

// ArchivePaths are what the receive archives before the data is replaced: every data entry not inside a tree that is archived, and of a service
// in no_archive only the databases.
func ArchivePaths(m *manifest.Manifest, group string) []string {
	var out []string
	for _, id := range m.GroupServices(group) {
		out = append(out, ServiceArchivePaths(m, group, id)...)
	}
	return out
}

// ServiceArchivePaths are ArchivePaths of one service of the group (an update archives the one service it recreates).
func ServiceArchivePaths(m *manifest.Manifest, group, id string) []string {
	var skip []string
	if g := m.FailoverGroups[group]; g.Receive != nil {
		skip = g.Receive.NoArchive
	}
	var out []string
	data := m.Services[id].Data
	for i, d := range data {
		if d.Kind == "files" && slices.Contains(skip, id) {
			continue
		}
		inside := false
		for j, o := range data {
			if _, ok := under(filepath.Clean(o.Path), d.Path); ok && j != i && o.Kind == "files" && !slices.Contains(skip, id) {
				inside = true
			}
		}
		if !inside {
			out = append(out, filepath.Clean(d.Path))
		}
	}
	return out
}

// ReceivePlan is the home's receive of a group's data from its backup (docs/rollout/failover.md, M4d, E3c), the Go form of failback-recv-*.sh: clear an
// earlier failback's leftovers, stop the group's services here (their undo starts nothing: until the data is in, the backup's copies are the
// ones to run, and the backup starts them again when this plan is undone), pause the jobs that read the data, archive it, stage the backup's
// copy, install it, start the services that go first and wait until they are healthy (the point of no return: from then on the home serves),
// start the rest, resume the jobs.
func ReceivePlan(r Receive, id string) (executor.Plan, error) {
	g, ok := r.M.FailoverGroups[r.Group]
	if !ok || g.Receive == nil {
		return executor.Plan{}, fmt.Errorf("group %s has no receive block in the manifest", r.Group)
	}
	rc := g.Receive
	tries, every, pauseMax := r.HealthTries, r.HealthEvery, r.PauseMax
	if tries <= 0 {
		tries = 20
	}
	if every <= 0 {
		every = 3 * time.Second
	}
	if pauseMax <= 0 {
		pauseMax = 2 * time.Hour
	}
	svcs := r.M.GroupServices(r.Group)
	dir := func(id string) string { return r.M.Services[id].ComposeDir(g.Home) }
	steps := []executor.Step{ClearStep(r.Steps.Root, r.Bin, r.M, r.Group, r.HomeDir)}
	for _, id := range svcs {
		st := r.Steps.Stop(dir(id), rc.Containers[id]...)
		st.Undo = nil
		steps = append(steps, st)
	}
	for _, j := range rc.PauseJobs {
		steps = append(steps, r.Steps.PauseJob(r.DataDir, j, pauseMax))
	}
	if paths := ArchivePaths(r.M, r.Group); len(paths) > 0 {
		steps = append(steps, r.Steps.BackupData(paths, Archive(r.HomeDir, r.Group, id)))
	}
	steps = append(steps, Stage(r.Stager, r.M, r.Group, r.HomeDir), InstallStep(r.Steps.Root, r.Bin, r.M, r.Group, r.HomeDir))
	steps = append(steps, startSteps(r, g.Home, rc, svcs, tries, every, true)...)
	for _, j := range rc.PauseJobs {
		steps = append(steps, r.Steps.ResumeJob(r.DataDir, j))
	}
	return executor.Plan{ID: id, Named: true, Group: r.Group, Kind: KindReceive, Steps: steps}, nil
}

// startSteps start the group's services on the home: the ones that go first, each waited for until healthy, then the rest. With commit the first
// of them is the receive's point of no return (the home serves from it on).
func startSteps(r Receive, home string, rc *manifest.GroupReceive, svcs []string, tries int, every time.Duration, commit bool) []executor.Step {
	dir := func(id string) string { return r.M.Services[id].ComposeDir(home) }
	var steps []executor.Step
	first := map[string]bool{}
	for i, f := range rc.StartFirst {
		first[f.Service] = true
		steps = append(steps, r.Steps.Start(dir(f.Service), rc.Containers[f.Service]...))
		w := r.Steps.WaitHealthy(f.Healthy, tries, every)
		w.Commit = commit && i == 0
		steps = append(steps, w)
	}
	committed := !commit || len(rc.StartFirst) > 0
	for _, id := range svcs {
		if first[id] {
			continue
		}
		st := r.Steps.Start(dir(id), rc.Containers[id]...)
		if !committed {
			st.Commit, committed = true, true
		}
		steps = append(steps, st)
	}
	return steps
}

// QuiescePlan stops the group's services on the home, as the first steps of a receive do, and nothing else: the data stays as it is. A step that
// fails starts the ones already stopped again.
func QuiescePlan(r Receive, id string) (executor.Plan, error) {
	g, ok := r.M.FailoverGroups[r.Group]
	if !ok || g.Receive == nil {
		return executor.Plan{}, fmt.Errorf("group %s has no receive block in the manifest", r.Group)
	}
	var steps []executor.Step
	for _, sid := range r.M.GroupServices(r.Group) {
		steps = append(steps, r.Steps.Stop(r.M.Services[sid].ComposeDir(g.Home), g.Receive.Containers[sid]...))
	}
	return executor.Plan{ID: id, Named: true, Group: r.Group, Kind: KindQuiesce, Steps: steps}, nil
}

// UnquiescePlan starts the group's services on the home again, in a receive's order (the ones that go first, healthy, then the rest).
func UnquiescePlan(r Receive, id string) (executor.Plan, error) {
	g, ok := r.M.FailoverGroups[r.Group]
	if !ok || g.Receive == nil {
		return executor.Plan{}, fmt.Errorf("group %s has no receive block in the manifest", r.Group)
	}
	tries, every := r.HealthTries, r.HealthEvery
	if tries <= 0 {
		tries = 20
	}
	if every <= 0 {
		every = 3 * time.Second
	}
	steps := startSteps(r, g.Home, g.Receive, r.M.GroupServices(r.Group), tries, every, false)
	for i := range steps {
		steps[i].Undo = nil // what is started again here stays up when another service does not start: it may have been running all along
	}
	return executor.Plan{ID: id, Named: true, Group: r.Group, Kind: KindUnquiesce, Steps: steps}, nil
}
