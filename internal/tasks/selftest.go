// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Selftest does nothing. It exists to prove, on every host, that the scheduler fires, the state database records, the status shows and the kill
// switch works, before any task that changes something is allowed to run.
type Selftest struct{}

func (Selftest) Name() string { return "selftest" }

func (Selftest) Plan(context.Context) (Plan, error) { return Plan{Note: "nothing to do"}, nil }

func (Selftest) Apply(context.Context, Plan) ([]Outcome, error) { return nil, nil }

// Deps is what the tasks that touch the host need.
type Deps struct {
	Docker dockeract.API
	Home   string
	Now    func() time.Time // default time.Now
}

// ForHost builds the tasks the host's manifest asks for, with their settings.
func ForHost(m *manifest.Manifest, self string, d Deps) ([]Entry, error) {
	var out []Entry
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
			compose, unresolved := ComposeImages(d.Home, m, self)
			return append(e, compose...), unresolved
		}
		out = append(out, Entry{Task: &Prune{Docker: d.Docker, Set: set, Static: static, Now: d.Now}, Cfg: cfg})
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
	return out, nil
}
