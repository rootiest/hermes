// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// liveGroups are the real groups this host can decide for real once they are taken over (docs/rollout/failover.md, M4e): it is one of their deciders, in
// order (docs/rollout/second-backup.md), and one of their backups, where the plans run (asking another host to run them is not built).
func liveGroups(m *manifest.Manifest, self string) []string {
	var out []string
	for _, name := range sortedGroupNames(m) {
		g := m.FailoverGroups[name]
		if g.Check != nil && !g.Drill && (m.Cloudflare != nil || g.Check.Pool == "") && slices.Contains(m.Deciders(name), self) && slices.Contains(g.Backups, self) {
			out = append(out, name)
		}
	}
	return out
}

// decidedHere are the groups this host decides now: taken over here, and the live decider's last whole run no older than failover.DecidingFor. A run that
// takes longer carries out a plan, which is recorded as running. A Hermes that restarts over and over, and ends no run, decides nothing.
func decidedHere(ctx context.Context, m *manifest.Manifest, self string, db *state.DB, now time.Time) ([]string, error) {
	var out []string
	for _, name := range liveGroups(m, self) {
		if _, on, err := failover.ReadTakeover(failover.TakeoverPath(dataDir(), name)); err != nil {
			return nil, err
		} else if !on {
			continue
		}
		raw, ran, err := db.LoadShadow(ctx, failover.LiveStateKey(name))
		if err != nil {
			return nil, err
		}
		plan, err := db.RunningPlan(ctx, name)
		if err != nil {
			return nil, err
		}
		if plan != nil || (raw != nil && now.Sub(ran) <= failover.DecidingFor) {
			out = append(out, name)
		}
	}
	return out, nil
}

// deciderProblems are the lines of /problems about the groups this host is the first decider of: one that is not taken over here, which is then a later
// decider's or nobody's, and one whose decider does not run. started is when this Hermes started: a decider needs a moment for its first run.
func deciderProblems(m *manifest.Manifest, self string, db *state.DB, started time.Time, now func() time.Time) func(context.Context) []string {
	return func(ctx context.Context) []string {
		var out []string
		decided, derr := decidedHere(ctx, m, self, db, now())
		for _, name := range liveGroups(m, self) {
			if m.Decider(name) != self {
				continue
			}
			_, on, err := failover.ReadTakeover(failover.TakeoverPath(dataDir(), name))
			switch {
			case err != nil:
				out = append(out, fmt.Sprintf("failover group %s: its takeover file cannot be read: %v", name, err))
			case !on:
				out = append(out, fmt.Sprintf("failover group %s is not taken over: %s decides it first and does not (hermes failover takeover %s)", name, self, name))
			case derr == nil && !slices.Contains(decided, name) && now().Sub(started) > 2*failover.DecidingFor:
				out = append(out, fmt.Sprintf("failover group %s: its decider does not run here, though it is taken over (the log of Hermes says why)", name))
			}
		}
		return out
	}
}

// liveSeverity is how a live decider's notices are sent: the ones the bash watchers sent at high priority (took over, blocked, a failback that
// failed) are critical, so a maintenance window does not hold them; the rest are warnings.
func liveSeverity(n failover.Note) string {
	if strings.HasPrefix(n.Title, "DRILL: ") { // a drill of the group is never urgent
		return string(manifest.SeverityWarn)
	}
	if n.Priority == "high" || n.Priority == "urgent" {
		return string(manifest.SeverityCritical)
	}
	return string(manifest.SeverityWarn)
}

// liveGrace is how long a stopping Hermes waits for a promotion or failback in progress: the home of a failback reads its data from this daemon, and a
// plan that ends needs no carrying on by a release that may build it otherwise. One that takes longer is left to be resumed. It runs beside
// updateGrace and must stay, with it, inside the unit's TimeoutStopSec (deploy/hermes.service).
const liveGrace = 10 * time.Minute

// startLive runs the live decider of each real group this host decides and is the first backup of. A group is judged only once `hermes failover
// takeover` has taken it over from its bash watcher (the takeover file); until then the runner does nothing and the shadow keeps recording.
func startLive(ctx context.Context, m *manifest.Manifest, self, home string, e *notify.Engine, lender *replicate.Lender, health *daemonHealth) func() {
	groups := liveGroups(m, self)
	if len(groups) == 0 {
		return func() {}
	}
	reportStopped := func(err error) {
		for _, name := range groups {
			health.Set("live:"+name, "failover "+name, "not deciding", err, 0)
		}
	}
	if e == nil || lender == nil {
		log.Printf("live: this host decides %v but has no notifications or no lending window: it cannot take them over", groups)
		var missing []string
		if e == nil {
			missing = append(missing, "no notifications")
		}
		if lender == nil {
			missing = append(missing, "no lending window")
		}
		reportStopped(errors.New(strings.Join(missing, " and ")))
		return func() {}
	}
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		log.Printf("live: this host decides %v but has no host key to ask the home to receive: it cannot take them over", groups)
		reportStopped(errors.New("no host key to ask the home to receive"))
		return func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("live: %v; it cannot take groups over", err)
		reportStopped(err)
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	for _, name := range groups {
		marker := m.GroupMarker(name)
		if !filepath.IsAbs(marker) {
			marker = filepath.Join(home, marker)
		}
		probes := probesFor(m, name, self, home)
		if len(m.Deciders(name)) > 1 { // held as every decider holds the group (docs/rollout/second-backup.md, "A hold on every decider")
			probes.Held = syncedHold(m, name, self)
		}
		tier, silent := tierFor(m, name, self, marker, db, liveTierProbes(m, name, home), time.Now)
		l := &failover.Live{Group: name, Config: policyConfig(m, name, self), Observe: probes.Observe,
			File: failover.TakeoverPath(dataDir(), name), DB: db, Logf: log.Printf,
			Health: func(err error) {
				health.Set("live:"+name, "failover "+name, "cannot be judged", err, liveErrorDelay(err))
			},
			Do:        groupActions(m, name, self, home, e, lender, db, k, liveSeverity),
			Marker:    func() bool { _, err := os.Stat(marker); return err == nil },
			Lock:      func() (func(), error) { return lockFile(liveRunLock(name), 0) },
			ReadyFile: failover.ReadyPath(dataDir(), name), DrillFile: failover.DrillPath(dataDir(), name), QuiescedFile: failover.QuiescedPath(dataDir(), name),
			Tier: tier, Shared: len(m.Deciders(name)) > 1, AskOnly: askOnlyFor(m, name, self, db, silent, time.Now),
			NoPool: probes.Pool == "", Grace: liveGrace}
		until := "until then the shadow only records"
		if m.Decider(name) != self {
			until = "until then nothing is decided here (a later decider runs no shadow)"
		}
		log.Printf("live: group %s: this host decides it for real once `hermes failover takeover %s` has taken it over; %s", name, name, until)
		running.Add(1)
		go func() { defer running.Done(); l.Run(ctx) }()
	}
	return sync.OnceFunc(func() { cancel(); running.Wait(); db.Close() })
}

func liveErrorDelay(err error) time.Duration {
	if err == nil {
		return 0
	}
	var syn *json.SyntaxError
	var pe *fs.PathError
	if errors.As(err, &syn) || errors.As(err, &pe) {
		return 0
	}
	return networkProblemDelay
}
