// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Compose labels that tie a container to its service: the working directory is what the manifest's compose directory resolves to.
const labelWorkingDir = "com.docker.compose.project.working_dir"

// DiskGuardSettings are the disk-guard task's settings with defaults filled in.
type DiskGuardSettings struct {
	Path       string // "" means the Engine's data directory
	Low        int64  // bytes
	Resume     int64  // bytes; more than Low
	Stop       []string
	AutoResume bool
	PruneFirst bool
}

// DiskGuardSettingsFrom resolves the manifest's settings.
func DiskGuardSettingsFrom(c manifest.DiskGuardConfig) (DiskGuardSettings, error) {
	low, err := manifest.ParseSize(c.Low)
	if err != nil {
		return DiskGuardSettings{}, fmt.Errorf("low: %w", err)
	}
	s := DiskGuardSettings{Path: c.Path, Low: low, Resume: low + 2<<30, Stop: c.Stop, AutoResume: c.AutoResume, PruneFirst: c.PruneFirst == nil || *c.PruneFirst}
	if c.Resume != "" {
		if s.Resume, err = manifest.ParseSize(c.Resume); err != nil {
			return s, fmt.Errorf("resume: %w", err)
		}
	}
	return s, nil
}

// DiskGuard watches free space on the filesystem Docker keeps its data on. Under Low it stops the containers of the services in Stop (the CI runners), so
// CI can never crowd out the standby data; it first runs the prune plan, if that task is on, since freeing space may make stopping unnecessary. It never
// starts anything again unless AutoResume is set, and then only once free space is back over Resume and never a service that is paused while the host
// is promoted. What it stopped is remembered in the state database, so a restart neither forgets it nor starts what a person stopped. It replaces the
// guard half of maintain.sh (which never restarted the runner either).
type DiskGuard struct {
	Docker   dockeract.API
	State    *state.DB
	Set      DiskGuardSettings
	Dirs     map[string]string // service id -> its Compose working directory on this host
	Paused   map[string]bool   // service ids that are paused while the host is promoted
	Promoted func() bool       // the host's promoted marker exists
	Statfs   func(path string) (freeBytes int64, err error)
	// PruneFirst: the prune task and its settings, used only when it is configured on and the kill switch is off.
	Prune      *Prune
	PruneCfg   Config
	KillSwitch string
	Now        func() time.Time
}

func (g *DiskGuard) Name() string { return "disk-guard" }

func (g *DiskGuard) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func statfsFree(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// measure reports the free bytes on the guarded filesystem and the path that was measured.
func (g *DiskGuard) measure(ctx context.Context) (int64, string, error) {
	path := g.Set.Path
	if path == "" {
		var err error
		if path, err = g.Docker.RootDir(ctx); err != nil {
			return 0, "", err
		}
	}
	statfs := g.Statfs
	if statfs == nil {
		statfs = statfsFree
	}
	free, err := statfs(path)
	return free, path, err
}

// targets are the containers of the services in Stop, by Compose working directory, with the service each belongs to.
func (g *DiskGuard) targets(cts []dockeract.Container) []target {
	byDir := map[string]string{}
	for id, dir := range g.Dirs {
		byDir[dir] = id
	}
	var out []target
	for _, c := range cts {
		if id, ok := byDir[c.Labels[labelWorkingDir]]; ok && c.Labels[labelWorkingDir] != "" {
			for _, s := range g.Set.Stop {
				if s == id {
					out = append(out, target{c, id})
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].c.Name < out[j].c.Name })
	return out
}

type target struct {
	c       dockeract.Container
	service string
}

func gib(b int64) string { return fmt.Sprintf("%.1f GB", float64(b)/float64(1<<30)) }

func (g *DiskGuard) Plan(ctx context.Context) (Plan, error) {
	free, path, err := g.measure(ctx)
	if err != nil {
		return Plan{}, fmt.Errorf("cannot read free space: %w", err)
	}
	cts, err := g.Docker.Containers(ctx)
	if err != nil {
		return Plan{}, err
	}
	tripped, err := g.State.GetGuard(ctx, g.Name())
	if err != nil {
		return Plan{}, err
	}
	targets := g.targets(cts)
	summary := fmt.Sprintf("%s free on %s (low %s, resume %s)", gib(free), path, gib(g.Set.Low), gib(g.Set.Resume))
	var items []Item

	switch {
	case free < g.Set.Low:
		for _, t := range targets {
			if t.c.State == "running" {
				items = append(items, Item{Kind: "stop", ID: t.c.Name, Reason: fmt.Sprintf("%s free, under the low mark of %s", gib(free), gib(g.Set.Low))})
			}
		}
		return Plan{Items: items, Note: "LOW: " + summary + fmt.Sprintf("; %d runners running", len(items))}, nil
	case tripped != nil:
		// Something this guard stopped. Forget it once none of those containers is stopped any more (a person started or removed them).
		stoppedNow := g.stillStopped(tripped, targets)
		if len(stoppedNow) == 0 {
			return Plan{Items: []Item{{Kind: "forget", ID: g.Name(), Reason: "the containers it stopped are running again or gone"}}, Note: summary}, nil
		}
		if g.Set.AutoResume && free >= g.Set.Resume {
			promoted := g.Promoted != nil && g.Promoted()
			for _, t := range stoppedNow {
				if promoted && g.Paused[t.service] {
					continue // it is meant to be stopped while this host is promoted
				}
				items = append(items, Item{Kind: "start", ID: t.c.Name, Reason: fmt.Sprintf("%s free, over the resume mark of %s", gib(free), gib(g.Set.Resume))})
			}
			return Plan{Items: items, Note: summary}, nil
		}
		return Plan{Note: summary + fmt.Sprintf("; tripped %s, waiting to be started", tripped.Tripped.Format("2006-01-02 15:04 UTC"))}, nil
	}
	return Plan{Note: "ok: " + summary}, nil
}

// stillStopped lists the targets the guard stopped that are not running now.
func (g *DiskGuard) stillStopped(tripped *state.Guard, targets []target) []target {
	was := map[string]bool{}
	for _, n := range tripped.Stopped {
		was[n] = true
	}
	var out []target
	for _, t := range targets {
		if was[t.c.Name] && t.c.State != "running" {
			out = append(out, t)
		}
	}
	return out
}

func (g *DiskGuard) pruneAllowed() bool {
	if !g.Set.PruneFirst || g.Prune == nil || g.PruneCfg.Mode != manifest.ModeOn {
		return false
	}
	return !killSwitchOn(g.KillSwitch)
}

func (g *DiskGuard) Apply(ctx context.Context, plan Plan) ([]Outcome, error) {
	out := make([]Outcome, len(plan.Items))
	stops := false
	for _, it := range plan.Items {
		if it.Kind == "stop" {
			stops = true
		}
	}

	// Try to free space first, so that stopping the runner is the last resort.
	var prunedNote string
	if stops && g.pruneAllowed() {
		if pp, err := g.Prune.Plan(ctx); err == nil && len(pp.Items) > 0 && len(pp.Items) <= g.PruneCfg.MaxObjects && pp.Bytes() <= g.PruneCfg.MaxBytes {
			if _, err := g.Prune.Apply(ctx, pp); err == nil {
				prunedNote = fmt.Sprintf("pruned %d objects first", len(pp.Items))
			}
		}
		if free, _, err := g.measure(ctx); err == nil && free >= g.Set.Low {
			for i, it := range plan.Items {
				if it.Kind == "stop" {
					out[i] = Outcome{State: state.ItemSkipped, Err: fmt.Sprintf("freed enough: %s free after pruning", gib(free))}
				}
			}
			return out, nil
		}
	}

	cts, err := g.Docker.Containers(ctx)
	if err != nil {
		return nil, err
	}
	byName := map[string]dockeract.Container{}
	for _, c := range cts {
		byName[c.Name] = c
	}
	tripped, _ := g.State.GetGuard(ctx, g.Name())
	stoppedNow := map[string]bool{}
	if tripped != nil {
		for _, n := range tripped.Stopped {
			stoppedNow[n] = true
		}
	}
	free, _, _ := g.measure(ctx)
	changed := false
	for i, it := range plan.Items {
		c, exists := byName[it.ID]
		switch it.Kind {
		case "stop":
			switch {
			case !exists:
				out[i] = Outcome{State: state.ItemSkipped, Err: "already gone"}
			case c.State != "running":
				out[i] = Outcome{State: state.ItemSkipped, Err: "already " + c.State}
			default:
				if err := g.Docker.StopContainer(ctx, c.ID, 30*time.Second); err != nil && !errors.Is(err, dockeract.ErrNotFound) {
					out[i] = Outcome{State: state.ItemFailed, Err: err.Error()}
					continue
				}
				out[i] = Outcome{State: state.ItemDone, Err: prunedNote}
				stoppedNow[it.ID], changed = true, true
			}
		case "start":
			switch {
			case !exists:
				out[i] = Outcome{State: state.ItemSkipped, Err: "already gone"}
				delete(stoppedNow, it.ID)
				changed = true
			case c.State == "running":
				out[i] = Outcome{State: state.ItemSkipped, Err: "already running"}
				delete(stoppedNow, it.ID)
				changed = true
			default:
				if err := g.Docker.StartContainer(ctx, c.ID); err != nil {
					out[i] = Outcome{State: state.ItemFailed, Err: err.Error()}
					continue
				}
				out[i] = Outcome{State: state.ItemDone}
				delete(stoppedNow, it.ID)
				changed = true
			}
		case "forget":
			out[i] = Outcome{State: state.ItemDone}
			stoppedNow, changed = map[string]bool{}, true
		default:
			out[i] = Outcome{State: state.ItemFailed, Err: "unknown kind " + it.Kind}
		}
	}
	if changed {
		if len(stoppedNow) == 0 {
			err = g.State.ClearGuard(ctx, g.Name())
		} else {
			names := make([]string, 0, len(stoppedNow))
			for n := range stoppedNow {
				names = append(names, n)
			}
			sort.Strings(names)
			at := g.now()
			if tripped != nil {
				at = tripped.Tripped
			}
			err = g.State.SetGuard(ctx, state.Guard{Task: g.Name(), Tripped: at, Stopped: names, FreeBytes: free})
		}
		if err != nil {
			return out, fmt.Errorf("recording what the guard stopped: %w", err)
		}
	}
	return out, nil
}

// Problems is the line the status page shows: low disk always (also in dry-run and under the kill switch, since it is a fact about the disk), and what
// the guard stopped for as long as it stays stopped.
func (g *DiskGuard) Problems(ctx context.Context) []string {
	free, path, err := g.measure(ctx)
	if err != nil {
		return []string{fmt.Sprintf("task disk-guard cannot read free space: %v", err)}
	}
	tripped, _ := g.State.GetGuard(ctx, g.Name())
	var parts []string
	if free < g.Set.Low {
		parts = append(parts, fmt.Sprintf("low: %s free on %s (under %s)", gib(free), path, gib(g.Set.Low)))
	}
	if tripped != nil && len(tripped.Stopped) > 0 {
		how := "start them when you are ready"
		if g.Set.AutoResume {
			how = fmt.Sprintf("they start again at %s free", gib(g.Set.Resume))
		}
		parts = append(parts, fmt.Sprintf("stopped since %s: %s; %s", tripped.Tripped.Format("15:04 UTC"), strings.Join(tripped.Stopped, ", "), how))
	}
	if len(parts) == 0 {
		return nil
	}
	return []string{"task disk-guard " + strings.Join(parts, "; ")}
}
