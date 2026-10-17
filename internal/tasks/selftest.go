// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Selftest does nothing. It exists to prove, on every host, that the scheduler fires, the state database records, the status shows and the kill
// switch works, before any task that changes something is allowed to run.
type Selftest struct{}

func (Selftest) Name() string { return "selftest" }

func (Selftest) Plan(context.Context) (Plan, error) { return Plan{Note: "nothing to do"}, nil }

func (Selftest) Apply(context.Context, Plan) ([]Outcome, error) { return nil, nil }

// ForHost builds the tasks a host's manifest asks for, with their settings.
func ForHost(h manifest.Host) ([]Entry, error) {
	var out []Entry
	if h.Maintenance == nil {
		return out, nil
	}
	if c := h.Maintenance.Selftest; c != nil {
		cfg, err := ConfigFrom(*c)
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Task: Selftest{}, Cfg: cfg})
	}
	return out, nil
}
