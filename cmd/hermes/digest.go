// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"path/filepath"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/ntfy"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
)

// fleetIconFindings gathers every host's icon findings from the fleet view (each host's catalog drift carries them), for the witness's weekly digest. A
// host that could not be asked, or has not scanned yet, is named so the digest can say its findings may be missing. local is this host's own view; without
// it (the command line) this host is asked through its own API like any other.
func fleetIconFindings(m *manifest.Manifest, self string, local func() *catalog.View) func(context.Context) ([]tasks.DigestFinding, []string, error) {
	return iconFindingsOf(newFleet(m, self, local))
}

func newFleet(m *manifest.Manifest, self string, local func() *catalog.View) *api.Fleet {
	f := &api.Fleet{Self: self, Manifest: m, Local: local}
	if local == nil {
		f.Self = "" // no view of our own to hand over: ask this host's API like any other
	}
	return f
}

// iconFindingsOf reads the icon findings out of a fleet's views.
func iconFindingsOf(f *api.Fleet) func(context.Context) ([]tasks.DigestFinding, []string, error) {
	return func(ctx context.Context) ([]tasks.DigestFinding, []string, error) {
		var out []tasks.DigestFinding
		var unreachable []string
		for _, e := range f.Collect(ctx) {
			if e.Error != "" || e.Stale {
				unreachable = append(unreachable, e.Name)
			}
			if e.View == nil {
				continue
			}
			for _, d := range e.View.Drift {
				if strings.HasPrefix(d.Code, "icon-") {
					out = append(out, tasks.DigestFinding{Host: e.Name, Service: d.Service, Code: d.Code, Message: d.Message})
				}
			}
		}
		return out, unreachable, nil
	}
}

// ntfyNotifier sends through the ntfy credentials in an env file. The file is read when a message is sent, so a missing or broken file fails that run
// (and shows in /problems) instead of keeping the daemon from starting.
func ntfyNotifier(home, envFile string) func(ctx context.Context, title, body string) error {
	path := envFile
	if !filepath.IsAbs(path) {
		path = filepath.Join(home, path)
	}
	return func(ctx context.Context, title, body string) error {
		s, err := ntfy.FromEnvFile(path)
		if err != nil {
			return err
		}
		return s.Send(ctx, ntfy.Message{Title: title, Body: body, Tags: []string{"art"}, Priority: 3})
	}
}
