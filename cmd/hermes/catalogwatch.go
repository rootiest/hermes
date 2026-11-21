// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// catalogWatchEvery is how often the daemon compares the status page's catalog with the manifest (docs/catalog.md, "The status page's catalog").
const catalogWatchEvery = 10 * time.Minute

// catalogNoticeEvery is the least time between two notices of new catalog mismatches on one host.
const catalogNoticeEvery = 24 * time.Hour

// hubEntry is the part of a status page catalog entry (rootiest-hub config/catalog.json) the comparison reads.
type hubEntry struct {
	ID        string   `json:"id"`
	Host      string   `json:"host"`
	Service   string   `json:"service"`
	Hermes    *bool    `json:"hermes"`
	TCP       []string `json:"tcp"`
	Heartbeat string   `json:"heartbeat"`
}

// catalogDrift compares the status page's catalog (raw, its JSON) with the manifest (rootiest-hub#138, hermes#242): an entry that names no
// manifest service, or one the manifest does not have, or whose hostname is not one of that service's edge hostnames, is drift catalog:<id> at
// warn; a manifest service with edge hostnames that no entry names is catalog:<service> at info, since not every service needs to be on the
// page. Entries marked "hermes": false are not Hermes services and are left out; an entry checked by TCP or a heartbeat has no edge hostname
// to compare.
func catalogDrift(raw []byte, m *manifest.Manifest) ([]catalog.Drift, error) {
	var c struct {
		Services []hubEntry `json:"services"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	var out []catalog.Drift
	warn := func(e hubEntry, format string, args ...any) {
		out = append(out, catalog.Drift{Severity: catalog.Warn, Code: "catalog:" + e.ID, Service: e.Service, Message: fmt.Sprintf(format, args...)})
	}
	named := map[string]bool{}
	for _, e := range c.Services {
		if e.Hermes != nil && !*e.Hermes {
			continue
		}
		named[e.Service] = true
		s, ok := m.Services[e.Service]
		var hosts []string
		if s.Edge != nil {
			hosts = s.Edge.Hostnames
		}
		switch {
		case e.Service == "":
			warn(e, "the status page's entry %q names no manifest service (and is not marked \"hermes\": false)", e.ID)
		case !ok:
			warn(e, "the status page's entry %q names service %q, which the manifest does not have", e.ID, e.Service)
		case len(e.TCP) == 0 && e.Heartbeat == "" && !slices.Contains(hosts, e.Host):
			warn(e, "the status page checks %s for %s, which is not one of its edge hostnames (%s)", e.Host, e.Service, strings.Join(hosts, ", "))
		}
	}
	var missing []string
	for id, s := range m.Services {
		if s.Edge != nil && len(s.Edge.Hostnames) > 0 && !named[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	for _, id := range missing {
		out = append(out, catalog.Drift{Severity: catalog.Info, Code: "catalog:" + id, Service: id,
			Message: fmt.Sprintf("no entry of the status page's catalog checks %s (%s)", id, strings.Join(m.Services[id].Edge.Hostnames, ", "))})
	}
	return out, nil
}

// hubCatalogPath is where the status page's catalog is on this host: catalog.json in the compose directory of a service the host runs, on a
// host the manifest's status_page lists. "" when this host runs no status page or none of its services' directories holds one.
func hubCatalogPath(m *manifest.Manifest, self, home string) string {
	if m.StatusPage == nil || !slices.Contains(m.StatusPage.Hosts, self) {
		return ""
	}
	ids := make([]string, 0, len(m.Services))
	for id := range m.Services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := m.Services[id]
		if s.Compose == "" || s.Home != self && !slices.Contains(s.Live, self) && !slices.Contains(s.Fallbacks, self) {
			continue
		}
		p := filepath.Join(home, s.Compose, "catalog.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// catalogWatch compares the status page's deployed catalog with the manifest in the daemon: its findings become drift, and warnings that were
// not there before become one notice, at most one a day. A manifest change (a renamed service, a moved hostname) never runs the hub's CI, so
// this is where it shows. What it has told the owner about is kept in a file, so a restart (every deploy) does not tell it again.
type catalogWatch struct {
	mu     sync.Mutex
	latest []catalog.Drift
	check  func() ([]catalog.Drift, error)
	path   string // the state file: the warnings already told and when the last notice went
	every  time.Duration
	first  time.Duration // before the first run; 1 minute unless set
	now    func() time.Time
	logf   func(string, ...any)
	notify func(title, body string) // nil: nobody
	self   string
}

// catalogSeen is the state file's content.
type catalogSeen struct {
	Sent time.Time `json:"sent"` // the last notice
	Seen []string  `json:"seen"` // the warnings told (or present when the file was first written), as driftKey
}

func driftKey(d catalog.Drift) string { return d.Code + " " + d.Message }

func startCatalogWatch(ctx context.Context, m *manifest.Manifest, self, home string, notify func(title, body string)) func() []catalog.Drift {
	file := hubCatalogPath(m, self, home)
	if file == "" {
		return func() []catalog.Drift { return nil }
	}
	w := &catalogWatch{
		check: func() ([]catalog.Drift, error) {
			raw, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			return catalogDrift(raw, m)
		},
		path: filepath.Join(dataDir(), "catalog-check.json"), every: catalogWatchEvery, now: time.Now, logf: log.Printf, notify: notify, self: self,
	}
	go w.Run(ctx)
	log.Printf("catalog: comparing the status page's catalog (%s) with the manifest every %s (docs/catalog.md)", file, catalogWatchEvery)
	return w.drift
}

// drift is the latest findings.
func (w *catalogWatch) drift() []catalog.Drift {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.latest)
}

// Run checks now (after w.first) and then every w.every until ctx ends.
func (w *catalogWatch) Run(ctx context.Context) {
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

func (w *catalogWatch) once() {
	ds, err := w.check()
	if err != nil {
		w.logf("catalog: the check could not run: %v", err) // the drift found last stays
		return
	}
	w.mu.Lock()
	w.latest = ds
	w.mu.Unlock()

	var warns []catalog.Drift
	var keys []string
	for _, d := range ds {
		if d.Severity == catalog.Warn {
			warns = append(warns, d)
			keys = append(keys, driftKey(d))
		}
	}
	var st catalogSeen
	b, err := os.ReadFile(w.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// The first run on this host: what is there now is known, not news.
		w.save(catalogSeen{Seen: keys})
		return
	case err != nil || json.Unmarshal(b, &st) != nil:
		w.logf("catalog: cannot read %s; starting it again", w.path)
		w.save(catalogSeen{Seen: keys})
		return
	}
	var fresh []catalog.Drift
	for _, d := range warns {
		if !slices.Contains(st.Seen, driftKey(d)) {
			fresh = append(fresh, d)
		}
	}
	now := w.now()
	if len(fresh) > 0 && w.notify != nil && now.Sub(st.Sent) >= catalogNoticeEvery {
		var body strings.Builder
		for _, d := range fresh {
			fmt.Fprintf(&body, "%s: %s\n", d.Code, d.Message)
		}
		body.WriteString("\n`hermes drift` on " + w.self + " lists them. Fix the entry in rootiest-hub config/catalog.json, or the service in rootiest-infra manifest/manifest.yaml.")
		w.notify(fmt.Sprintf("%s: %d new status page catalog mismatch(es)", w.self, len(fresh)), body.String())
		w.save(catalogSeen{Sent: now, Seen: keys})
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
		w.save(catalogSeen{Sent: st.Sent, Seen: kept})
	}
}

func (w *catalogWatch) save(st catalogSeen) {
	b, _ := json.Marshal(st)
	err := os.MkdirAll(filepath.Dir(w.path), 0o700)
	if err == nil {
		err = os.WriteFile(w.path, b, 0o600)
	}
	if err != nil {
		w.logf("catalog: cannot write %s: %v", w.path, err)
	}
}
