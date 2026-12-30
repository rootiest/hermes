// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Selftest does nothing. It exists to prove, on every host, that the scheduler fires, the state database records, the status shows and the kill
// switch works, before any task that changes something is allowed to run.
type Selftest struct{}

func (Selftest) Name() string { return "selftest" }

func (Selftest) Plan(context.Context) (Plan, error) { return Plan{Note: "nothing to do"}, nil }

func (Selftest) Apply(context.Context, Plan) ([]Outcome, error) { return nil, nil }

// Deps is what the tasks that touch the host need.
type Deps struct {
	Docker     dockeract.API
	Home       string
	Now        func() time.Time // default time.Now
	State      *state.DB        // the state database (the disk guard remembers what it stopped there)
	KillSwitch string           // the kill switch file (the disk guard only prunes first when it is absent)
	// IconFleet and Notify are what the witness's icon digest needs: every host's icon findings, and a way to send a message.
	IconFleet func(ctx context.Context) ([]DigestFinding, []string, error)
	Notify    func(ctx context.Context, title, body string) error
	// Update builds the update task (cmd/hermes: it runs `hermes update all` in the process, hermes #278).
	Update func() Task
	// Digest builds the weekly fleet digest (cmd/hermes: it asks the fleet and sends through the notification engine, docs/digest.md).
	Digest func() Task
	// Notices builds the watch on the providers' maintenance feeds (cmd/hermes: docs/provider-notices.md); on says whether the manifest has it send.
	Notices func(on func() bool) (Task, error)
}

// DefaultUpdateTimeout is the update task's timeout when the manifest gives none: one run updates its services one after another, each with a
// pull, an archive and a wait for health.
const DefaultUpdateTimeout = 2 * time.Hour

// ForHost builds the tasks the host's manifest asks for, with their settings.
func ForHost(m *manifest.Manifest, self string, d Deps) ([]Entry, error) {
	var out []Entry
	var pruneTask *Prune
	var pruneCfg Config
	mt := m.Hosts[self].Maintenance
	if mt == nil {
		return out, nil
	}
	if c := mt.Selftest; c != nil {
		cfg, err := ConfigFrom(*c)
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Task: Selftest{}, Cfg: cfg})
	}
	if c := mt.Prune; c != nil {
		cfg, err := ConfigFrom(c.TaskConfig)
		if err != nil {
			return nil, err
		}
		set, err := PruneSettingsFrom(*c)
		if err != nil {
			return nil, err
		}
		static := func() ([]neverEntry, []string) {
			var e []neverEntry
			for _, t := range m.ToolingImages {
				e = append(e, neverEntry{t, "tooling_images"})
			}
			e = append(e, neverEntry{RollbackTag, "the rollback tag hermes update keeps"})
			compose, unresolved := ComposeImages(d.Home, m, self)
			return append(e, compose...), unresolved
		}
		pruneTask, pruneCfg = &Prune{Docker: d.Docker, Set: set, Static: static, Now: d.Now}, cfg
		out = append(out, Entry{Task: pruneTask, Cfg: cfg})
	}
	if c := mt.CIVolumes; c != nil {
		cfg, err := ConfigFrom(c.TaskConfig)
		if err != nil {
			return nil, err
		}
		set, err := CIVolumesSettingsFrom(*c)
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Task: &CIVolumes{Docker: d.Docker, Set: set, Now: d.Now}, Cfg: cfg})
	}
	if c := mt.IconDigest; c != nil {
		if d.IconFleet == nil || d.Notify == nil {
			return nil, errors.New("icon-digest needs a way to ask the fleet and a way to send (the host's notify block)")
		}
		cfg, err := ConfigFrom(*c)
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Task: &IconDigest{Fleet: d.IconFleet, Send: d.Notify}, Cfg: cfg})
	}
	if c := mt.Digest; c != nil {
		if d.Digest == nil {
			return nil, errors.New("the digest task needs the fleet and the notification engine (cmd/hermes)")
		}
		cfg, err := ConfigFrom(*c)
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Task: d.Digest(), Cfg: cfg})
	}
	if c := mt.Update; c != nil {
		if d.Update == nil {
			return nil, errors.New("the update task needs the update command (cmd/hermes)")
		}
		cfg, err := ConfigFrom(*c)
		if err != nil {
			return nil, err
		}
		if c.Timeout == "" {
			cfg.Timeout = DefaultUpdateTimeout
		}
		out = append(out, Entry{Task: d.Update(), Cfg: cfg})
	}
	if c := mt.ProviderNotices; c != nil {
		if d.Notices == nil {
			return nil, errors.New("the provider-notices task needs the notification engine and the other hosts (cmd/hermes)")
		}
		cfg, err := ConfigFrom(*c)
		if err != nil {
			return nil, err
		}
		task, err := d.Notices(func() bool { return cfg.Mode == manifest.ModeOn && !killSwitchOn(d.KillSwitch) })
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Task: task, Cfg: cfg})
	}
	if c := mt.HARepairs; c != nil {
		cfg, err := ConfigFrom(c.TaskConfig)
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Task: HARepairsFrom(*c, d.Home), Cfg: cfg})
	}
	if c := mt.DiskGuard; c != nil {
		if d.State == nil {
			return nil, errors.New("disk-guard needs the state database")
		}
		cfg, err := ConfigFrom(c.TaskConfig)
		if err != nil {
			return nil, err
		}
		set, err := DiskGuardSettingsFrom(*c)
		if err != nil {
			return nil, err
		}
		dirs, paused := map[string]string{}, map[string]bool{}
		for _, id := range c.Stop {
			ms := m.Services[id]
			dirs[id] = composePath(d.Home, ms.ComposeDir(self))
			paused[id] = ms.PausedWhenPromoted
		}
		marker := m.Hosts[self].PromotedMarker
		promoted := func() bool {
			if marker == "" {
				return false
			}
			p := marker
			if !filepath.IsAbs(p) {
				p = filepath.Join(d.Home, p)
			}
			_, err := os.Stat(p)
			return err == nil
		}
		out = append(out, Entry{Task: &DiskGuard{Docker: d.Docker, State: d.State, Set: set, Dirs: dirs, Paused: paused, Promoted: promoted,
			Prune: pruneTask, PruneCfg: pruneCfg, KillSwitch: d.KillSwitch, Now: d.Now}, Cfg: cfg})
	}
	return out, nil
}

// composePath resolves a manifest compose directory the way the catalog does: absolute stands, relative is under the home directory.
func composePath(home, dir string) string {
	if filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(home, dir)
}
