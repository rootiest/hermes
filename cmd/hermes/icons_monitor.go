// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/icons"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// newIconFetcher is where rootiest-icons is read from; tests replace it. Gitea's API gets HERMES_ICONS_TOKEN when set (a workstation), else the
// host's ~/.config/hermes/gitea-icons-token when it exists.
var newIconFetcher = func() *icons.Fetcher {
	f := &icons.Fetcher{Token: strings.TrimSpace(os.Getenv("HERMES_ICONS_TOKEN"))}
	if home, err := os.UserHomeDir(); err == nil {
		f.TokenFile = filepath.Join(home, icons.DefaultTokenFile)
	}
	return f
}

// newIconMonitor builds the icon tracking of one host: upstream cache, deployed-vs-upstream judging, and the findings.
func newIconMonitor(m *manifest.Manifest, self, home, dockerSocket string, db *state.DB, logf func(string, ...any)) *icons.Monitor {
	return &icons.Monitor{
		Tracker: &icons.Tracker{State: db, Fetcher: newIconFetcher(), Sources: func() []string { return icons.SourcesFor(m, self) }, Logf: logf},
		Eval:    &icons.Evaluator{M: m, Self: self, State: db, Read: icons.Reader{Home: home, Docker: dockeract.New(dockerSocket)}},
		Logf:    logf,
	}
}

// startIcons runs the host's icon tracking in the background until ctx ends and returns what the catalog (drift) and the API use. A state database that
// cannot be opened is logged and icon tracking is off: the heartbeat pages and the catalog must never depend on it.
func startIcons(ctx context.Context, m *manifest.Manifest, self, home, dockerSocket string) (drift func() []catalog.Drift, status func() any, closeFn func()) {
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("hermes: icon tracking is off: %v", err)
		return nil, nil, func() {}
	}
	mon := newIconMonitor(m, self, home, dockerSocket, db, log.Printf)
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { mon.Run(sctx, 30*time.Second); close(done) }()
	log.Printf("hermes: icon tracking: %d upstream files for this host's services (state %s)", len(icons.SourcesFor(m, self)), defaultStatePath())
	drift = func() []catalog.Drift {
		var out []catalog.Drift
		for _, f := range mon.Findings() {
			out = append(out, catalog.Drift{Severity: catalog.Severity(f.Severity), Code: f.Code, Service: f.Service, Message: f.Message})
		}
		return out
	}
	status = func() any { return mon.Overview() }
	return drift, status, func() { cancel(); <-done; db.Close() }
}
