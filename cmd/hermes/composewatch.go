// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/composecheck"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// composeWatchEvery is how often the daemon runs the compose check (docs/compose.md, "In the daemon").
const composeWatchEvery = 10 * time.Minute

// composeNoticeEvery is the least time between two notices of new compose errors on one host.
const composeNoticeEvery = 24 * time.Hour

// composeWatch runs hermes compose check in the daemon: its findings become drift (compose:<rule>), and errors that were not there before become one
// notice, at most one a day. Before each check it trims every project's .bak/ to the newest composecheck.BackupKeep copies of each file. What it has told the owner about is kept in a file, so a restart (every deploy) does not tell it again.
type composeWatch struct {
	mu     sync.Mutex
	latest []composecheck.Finding
	check  func() ([]composecheck.Finding, error)
	trim   func() ([]composecheck.Trimmed, error) // nil: no trimming
	path   string                                 // the state file: the errors already told and when the last notice went
	every  time.Duration
	first  time.Duration // before the first run; 1 minute unless set
	now    func() time.Time
	logf   func(string, ...any)
	notify func(title, body string) // nil: nobody
	self   string
}

// composeSeen is the state file's content.
type composeSeen struct {
	Sent time.Time `json:"sent"` // the last notice
	Seen []string  `json:"seen"` // the errors told (or present when the file was first written), as findingKey
}

func findingKey(f composecheck.Finding) string { return f.Rule + " " + f.Project + "/" + f.Service }

func startComposeWatch(ctx context.Context, m *manifest.Manifest, self, home string, notify func(title, body string)) func() []catalog.Drift {
	w := &composeWatch{
		check: func() ([]composecheck.Finding, error) {
			return composecheck.Check(composecheck.Options{Home: home, Host: self, Manifest: m, DaemonJSON: "/etc/docker/daemon.json"})
		},
		trim: func() ([]composecheck.Trimmed, error) {
			return composecheck.TrimBackups(home, nil, composecheck.BackupKeep, false)
		},
		path: filepath.Join(dataDir(), "compose-check.json"), every: composeWatchEvery, now: time.Now, logf: log.Printf, notify: notify, self: self,
	}
	go w.Run(ctx)
	log.Printf("compose: checking ~/docker against the compose standard every %s, keeping the newest %d copies of each file in .bak/ (docs/compose.md)",
		composeWatchEvery, composecheck.BackupKeep)
	return w.drift
}

// drift is the latest findings as drift: an error of the standard is a warn (it is reported, it does not page), a warning is info.
func (w *composeWatch) drift() []catalog.Drift {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]catalog.Drift, 0, len(w.latest))
	for _, f := range w.latest {
		sev := catalog.Info
		if f.Level == "error" {
			sev = catalog.Warn
		}
		out = append(out, catalog.Drift{Severity: sev, Code: "compose:" + f.Rule, Service: f.Project, Container: f.Service, Message: f.Detail})
	}
	return out
}

// Run checks now (after w.first) and then every w.every until ctx ends.
func (w *composeWatch) Run(ctx context.Context) {
	first := w.first
	if first == 0 {
		first = time.Minute
	}
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		w.once()
		timer.Reset(w.every)
	}
}

func (w *composeWatch) once() {
	if w.trim != nil {
		ts, err := w.trim()
		for _, t := range ts {
			w.logf("compose: trimmed %s/.bak/%s (older than the newest %d copies of that file)", t.Project, t.File, composecheck.BackupKeep)
		}
		if err != nil {
			w.logf("compose: trimming .bak/: %v", err)
		}
	}
	fs, err := w.check()
	if err != nil {
		w.logf("compose: the check could not run: %v", err)
		return
	}
	w.mu.Lock()
	w.latest = fs
	w.mu.Unlock()

	var errs []composecheck.Finding
	var keys []string
	for _, f := range fs {
		if f.Level == "error" {
			errs = append(errs, f)
			keys = append(keys, findingKey(f))
		}
	}
	var st composeSeen
	b, err := os.ReadFile(w.path)
	switch {
	case os.IsNotExist(err):
		// The first run on this host: what is there now is known (the compose standard's phase 3 list), not news.
		w.save(composeSeen{Seen: keys})
		return
	case err != nil || json.Unmarshal(b, &st) != nil:
		w.logf("compose: cannot read %s; starting it again", w.path)
		w.save(composeSeen{Seen: keys})
		return
	}
	var fresh []composecheck.Finding
	for _, f := range errs {
		if !slices.Contains(st.Seen, findingKey(f)) {
			fresh = append(fresh, f)
		}
	}
	now := w.now()
	if len(fresh) > 0 && w.notify != nil && now.Sub(st.Sent) >= composeNoticeEvery {
		var body strings.Builder
		for _, f := range fresh {
			who := f.Project
			if f.Service != "" {
				who += "/" + f.Service
			}
			fmt.Fprintf(&body, "%s %s: %s\n", f.Rule, who, f.Detail)
		}
		body.WriteString("\n`hermes compose check` on " + w.self + " lists every finding; the rules are in rootiest-infra docs/compose-standard.md.")
		w.notify(fmt.Sprintf("%s: %d new compose standard error(s)", w.self, len(fresh)), body.String())
		w.save(composeSeen{Sent: now, Seen: keys})
		return
	}
	// Forget what was fixed (so it is news if it comes back); keep what is new but not told yet out of Seen, so the next notice carries it.
	var kept []string
	for _, k := range st.Seen {
		if slices.Contains(keys, k) {
			kept = append(kept, k)
		}
	}
	if !slices.Equal(kept, st.Seen) {
		w.save(composeSeen{Sent: st.Sent, Seen: kept})
	}
}

func (w *composeWatch) save(st composeSeen) {
	b, _ := json.Marshal(st)
	err := os.MkdirAll(filepath.Dir(w.path), 0o700)
	if err == nil {
		err = os.WriteFile(w.path, b, 0o600)
	}
	if err != nil {
		w.logf("compose: cannot write %s: %v", w.path, err)
	}
}
