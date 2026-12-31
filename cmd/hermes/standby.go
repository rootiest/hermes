// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// daemonStandbyChecker is standbyChecker for the daemon, which runs with NoNewPrivileges: the setgid crontab command is refused there, so an
// unreadable crontab is not a finding (it was a false "may not be able to start every service" warning at the first step of a promotion).
func daemonStandbyChecker(m *manifest.Manifest, group, self, home string, db *state.DB) *standby.Checker {
	c := standbyChecker(m, group, self, home, db)
	c.CrontabBlind = true
	return c
}

// standbyChecker is the readiness check of a group on its first backup, over the real Docker, compose, disk, replica records, home and crontab
// (docs/rollout/failover.md, "The standby readiness check"). db may be nil: the standby copies' freshness is then not judged.
func standbyChecker(m *manifest.Manifest, group, self, home string, db *state.DB) *standby.Checker {
	c := &standby.Checker{M: m, Group: group, Self: self, Home: home, Docker: dockeract.New(dockeract.DefaultSocket),
		Compose: standby.ComposeCLI, FreeBytes: standby.FreeBytes, Crontab: execCrontab{}.Read}
	if db != nil {
		c.Refreshed = func(ctx context.Context, service, part string) (time.Time, time.Duration, bool, error) {
			every := defaultReplicaEvery
			if s := m.Services[service].Replica; s != nil && s.Schedule != "" {
				if sc, err := schedule.Parse(s.Schedule); err == nil {
					if d, ok := sc.Every(); ok {
						every = d
					}
				}
			}
			runs, err := db.ReplicaRuns(ctx, service, part, time.Now().Add(-7*24*time.Hour), 200)
			if err != nil {
				return time.Time{}, every, false, err
			}
			for _, r := range runs { // newest first: a run that installed the copy (or found it already current)
				if r.Verdict == state.VerdictInstalled {
					return r.Finished, every, true, nil
				}
			}
			return time.Time{}, every, false, nil
		}
	}
	if g, ok := m.FailoverGroups[group]; ok {
		c.HomeImages = homeImages(m, g.Home, group)
	}
	c.HomeCompose = homeCompose(m)
	return c
}

// composeHashes is this host's GET /v1/compose/{service}: the hashed keys of the compose of a service it is the home of, read as check-standby
// reads its own (standby.ComposeCLI).
func composeHashes(m *manifest.Manifest, self, home string) api.ComposeHasher {
	return func(ctx context.Context, service string) (map[string]string, error) {
		svc, ok := m.Services[service]
		if !ok || svc.Home != self {
			return nil, nil
		}
		dir := svc.ComposeDir(self)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(home, dir)
		}
		cfg, err := standby.ComposeCLI(ctx, dir)
		if err != nil {
			return nil, err
		}
		if cfg.Hashes == nil {
			cfg.Hashes = map[string]string{}
		}
		return cfg.Hashes, nil
	}
}

// homeCompose asks a service's home for the hashed keys of its compose (GET /v1/compose/<service>); nil when the home has none to give (an older
// build answers 404).
func homeCompose(m *manifest.Manifest) func(context.Context, string) (map[string]string, error) {
	client := &http.Client{Timeout: 40 * time.Second} // the home runs docker compose config, as the check does here
	return func(ctx context.Context, service string) (map[string]string, error) {
		home := m.Services[service].Home
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerBase(m.Hosts[home])+"/v1/compose/"+url.PathEscape(service), nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		var a api.ComposeAnswer
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s answered %s", home, resp.Status)
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&a); err != nil {
			return nil, err
		}
		if a.Host != home || a.Service != service {
			return nil, fmt.Errorf("%s answered for %s's %s", home, a.Host, a.Service)
		}
		return a.Hashes, nil
	}
}

// homeImages asks the group's home which image each of the group's services runs: the image reference and its ID, so the backup can tell that it
// holds another one.
func homeImages(m *manifest.Manifest, home, group string) func(context.Context) (map[string]string, error) {
	set := homeImageSet(m, home, group)
	return func(ctx context.Context) (map[string]string, error) {
		h, err := set(ctx)
		if err != nil {
			return nil, err
		}
		out := make(map[string]string, len(h))
		for ref, im := range h {
			out[ref] = im.ID
		}
		return out, nil
	}
}

// homeImageSet asks the group's home which image each of the group's services runs (its /v1/services, the catalog's view of what is running): the
// image reference, its ID and the registry digests it was pulled as.
func homeImageSet(m *manifest.Manifest, home, group string) func(context.Context) (map[string]update.HomeImage, error) {
	return func(ctx context.Context) (map[string]update.HomeImage, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerBase(m.Hosts[home])+"/v1/services", nil)
		if err != nil {
			return nil, err
		}
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s answered %s", home, resp.Status)
		}
		var svcs []catalog.Service
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&svcs); err != nil {
			return nil, err
		}
		inGroup := map[string]bool{}
		for _, id := range m.GroupServices(group) {
			inGroup[id] = true
		}
		out := map[string]update.HomeImage{}
		for _, s := range svcs {
			if !inGroup[s.ID] {
				continue
			}
			for _, ct := range s.Containers {
				// the container's own image, which its ID and digests are of (a parked standby's image is its compose file's: hermes #350)
				if ref := ct.OwnImage(); ref != "" && ct.ImageID != "" && !strings.HasPrefix(ref, "sha256:") { // a container started by image ID has no reference to compare
					out[standby.Normalize(ref)] = update.HomeImage{ID: ct.ImageID, Digests: ct.ImageDigests}
				}
			}
		}
		return out, nil
	}
}

// loadManifestAndSelf is the manifest (this host's by default, validated) and this host's name in it; a non-zero code says why not.
func loadManifestAndSelf(path, host string, stderr io.Writer) (*manifest.Manifest, string, int) {
	if path == "" {
		path = defaultManifestPath()
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return nil, "", 1
	}
	if host == "" {
		if host = catalog.Self(m); host == "" {
			fmt.Fprintln(stderr, "hermes: this host is not in the manifest (use --host)")
			return nil, "", 1
		}
	}
	return m, host, 0
}

const checkStandbyUsage = "usage: hermes failover check-standby [--json] [--manifest FILE] [--host H] [--state FILE] <group>   (on the group's first backup)"

// failoverCheckStandby is `hermes failover check-standby <group>`: whether this backup can start the group's services, before it has to. Read-only;
// exit 1 when something fails (warnings do not).
func failoverCheckStandby(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover check-standby", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, checkStandbyUsage)
		return 2
	}
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	home, _ := os.UserHomeDir()
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	rep, err := standbyChecker(m, fs.Arg(0), self, home, db).Run(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "SERVICE\tCHECK\tRESULT\tDETAIL")
		for _, r := range rep.Results {
			svc := r.Service
			if svc == "" {
				svc = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", svc, r.Check, strings.ToUpper(string(r.Status)), r.Detail)
		}
		tw.Flush()
		fmt.Fprintf(stdout, "\ngroup %s on %s: %d failed, %d warnings\n", rep.Group, rep.Host, len(rep.With(standby.Fail)), len(rep.With(standby.Warn)))
	}
	if !rep.Ready() {
		return 1
	}
	return 0
}

// standbyReporter is the promote plan's first step: it makes the check, records what it found and tells a person, and never stops the promotion (a
// promotion with a known gap beats none: docs/rollout/failover.md). What it names is what the plan is about to meet. run is the check.
func standbyReporter(run func(context.Context) (standby.Report, error), group, self string, notify func(title, body string, critical bool)) func(context.Context) {
	return func(ctx context.Context) {
		rep, err := run(ctx)
		if err != nil {
			log.Printf("standby: group %s: the readiness check could not run: %v", group, err)
			return
		}
		sum := rep.Summary()
		if sum == "" {
			log.Printf("standby: group %s: ready to promote", group)
			return
		}
		log.Printf("standby: group %s is not fully ready to promote:\n%s", group, sum)
		title := fmt.Sprintf("%s may not be able to start every service of group %s", self, group)
		notify(title, sum+"\n\nThe promotion goes on: a promotion with a known gap beats none. `hermes failover check-standby "+group+"` shows the table.", len(rep.With(standby.Fail)) > 0)
	}
}

// standbyWatch is the standing report-only run of the readiness check (docs/rollout/failover.md): the first backup of each real group makes it every half hour, so
// a standby that drifts out of readiness is found on a quiet day, as drift findings (the status page shows them), not in an outage.
type standbyWatch struct {
	mu     sync.Mutex
	latest map[string]standby.Report // by group
	groups []string
	run    func(ctx context.Context, group string) (standby.Report, error)
	every  time.Duration
	first  time.Duration // before the first run; 2 minutes unless set
	again  time.Duration // before the second look at new skew; standbySecondLook unless set
	logf   func(string, ...any)
	// notify tells the owner when the standby comes to run other images than the home (nil: nobody), once per change that a second look confirms.
	notify func(title, body string)
	self   string
	homeOf func(group string) string
	// told is the skew last told, by group; path keeps it across restarts ("": in memory only), so a deploy does not tell it again.
	told map[string]string
	path string
	// seen is the skew found once and not told yet, by group. In memory only: a restart looks twice again.
	seen map[string]string
}

// loadTold reads the skew already told; a missing or unreadable file is nothing told.
func (w *standbyWatch) loadTold() {
	w.told = map[string]string{}
	if w.path == "" {
		return
	}
	if b, err := os.ReadFile(w.path); err == nil {
		if json.Unmarshal(b, &w.told) != nil {
			w.told = map[string]string{}
		}
	}
}

func (w *standbyWatch) saveTold() {
	if w.path == "" {
		return
	}
	b, _ := json.Marshal(w.told)
	err := os.MkdirAll(filepath.Dir(w.path), 0o700)
	if err == nil {
		err = os.WriteFile(w.path, b, 0o600)
	}
	if err != nil && w.logf != nil {
		w.logf("standby: cannot write %s: %v", w.path, err)
	}
}

// homeAsked says whether the report's home answered which images it runs: without that, skew was not judged.
func homeAsked(rep standby.Report) bool {
	for _, r := range rep.Results {
		if r.Check == standby.HomeUnasked {
			return false
		}
	}
	return true
}

// skewOf is the skew lines of a report, the version differences a promotion would meet.
func skewOf(rep standby.Report) string {
	var b strings.Builder
	for _, r := range rep.With(standby.Warn) {
		if r.Check == "skew" {
			b.WriteString(r.Service + ": " + r.Detail + "\n")
		}
	}
	return b.String()
}

// standbyWatchEvery is how often the standing check runs.
const standbyWatchEvery = 30 * time.Minute

// standbySecondLook is how long after finding new skew the check runs again, to tell it only if it is still there: a deploy that ships one image to
// both hosts replaces the containers one host after the other, and a check in between finds a difference that is gone a moment later.
const standbySecondLook = 5 * time.Minute

// drift is the findings of the latest reports: a failing check is a warning, a caveat (version skew, an image that would be pulled) is information.
func (w *standbyWatch) drift() []catalog.Drift {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []catalog.Drift
	for _, g := range w.groups {
		for _, r := range w.latest[g].Results {
			sev, code := catalog.Info, "standby-caveat"
			switch r.Status {
			case standby.Fail:
				sev, code = catalog.Warn, "standby-not-ready"
			case standby.Warn:
			default:
				continue
			}
			svc := r.Service
			if i := strings.Index(svc, "/"); i >= 0 {
				svc = svc[:i] // the manifest's service, not its compose service
			}
			out = append(out, catalog.Drift{Severity: sev, Code: code, Service: svc,
				Message: fmt.Sprintf("group %s's standby is not ready (%s): %s", g, r.Check, r.Detail)})
		}
	}
	return out
}

// Run checks every group now and then every w.every until ctx ends, and sooner (w.again) after a run that found new skew.
func (w *standbyWatch) Run(ctx context.Context) {
	first := w.first
	if first == 0 {
		first = 2 * time.Minute // the daemon has just started: let the catalog and the replica records settle first
	}
	again := w.again
	if again == 0 {
		again = standbySecondLook
	}
	w.loadTold()
	w.seen = map[string]string{}
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		next := w.every
		for _, g := range w.groups {
			rep, err := w.run(ctx, g)
			if err != nil {
				if w.logf != nil {
					w.logf("standby: group %s: the standing readiness check could not run: %v", g, err)
				}
				continue
			}
			w.mu.Lock()
			prev := w.latest[g].Summary()
			w.latest[g] = rep
			w.mu.Unlock()
			// A home that could not be asked (restarting in a deploy, or down) says nothing of skew: what was told stands until it answers.
			switch sk := skewOf(rep); {
			case !homeAsked(rep):
			case sk == w.told[g]:
				delete(w.seen, g)
			case sk != "" && sk != w.seen[g]: // new: told only if the second look finds the same
				w.seen[g] = sk
				next = min(next, again)
			default:
				if sk != "" && w.notify != nil {
					home := w.homeOf(g)
					w.notify(w.skewTitle(g),
						sk+"\nA promotion would start them, and a newer version may migrate the data so that "+home+" cannot read it back. `hermes update services --sync-standby "+g+"` on "+w.self+" pulls "+home+"'s.")
				}
				delete(w.seen, g)
				w.told[g] = sk
				w.saveTold()
			}
			if sum := rep.Summary(); sum != prev && w.logf != nil {
				if sum == "" {
					w.logf("standby: group %s is ready to promote", g)
				} else {
					w.logf("standby: group %s:\n%s", g, sum)
				}
			}
		}
		timer.Reset(next)
	}
}

func (w *standbyWatch) skewTitle(g string) string {
	return fmt.Sprintf("%s runs other images than %s for group %s", w.self, w.homeOf(g), g)
}

// skews says of each group's skew warning, by its title, whether it holds now; a group not judged yet, or whose home did not answer, is left out.
func (w *standbyWatch) skews() map[string]bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]bool{}
	for _, g := range w.groups {
		if rep, ok := w.latest[g]; ok && homeAsked(rep) {
			out[w.skewTitle(g)] = skewOf(rep) != ""
		}
	}
	return out
}

// startStandbyWatch runs the standing check for each real group this host is a backup of; the drift it returns is nil on any other host.
func startStandbyWatch(ctx context.Context, m *manifest.Manifest, self, home string, notify func(title, body string)) (drift func() []catalog.Drift, closeFn func()) {
	var groups []string
	for name, g := range m.FailoverGroups {
		if !g.Drill && slices.Contains(g.Backups, self) {
			groups = append(groups, name)
		}
	}
	if len(groups) == 0 {
		return nil, func() {}
	}
	sort.Strings(groups)
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("standby: the standing readiness check is off: %v", err)
		return nil, func() {}
	}
	w := &standbyWatch{latest: map[string]standby.Report{}, groups: groups, every: standbyWatchEvery, logf: log.Printf, notify: notify, self: self,
		path:   filepath.Join(dataDir(), "standby-skew.json"),
		homeOf: func(g string) string { return m.FailoverGroups[g].Home },
		run: func(ctx context.Context, g string) (standby.Report, error) {
			return daemonStandbyChecker(m, g, self, home, db).Run(ctx)
		}}
	skews := w.skews
	standingAlerts.Store(&skews)
	wctx, cancel := context.WithCancel(ctx)
	go w.Run(wctx)
	log.Printf("standby: checking that this host can start groups %v every %s (docs/rollout/failover.md, the standby readiness check)", groups, standbyWatchEvery)
	return w.drift, func() { cancel(); db.Close() }
}
