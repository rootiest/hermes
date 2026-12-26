// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// copyLag is how far behind the home a later decider's copy may be, when the home went down, for it to promote without a person (docs/rollout/second-backup.md, D2).
const copyLag = 30 * time.Minute

// tierProbes are what a decider asks about the deciders before it and the internet; variables for the tests.
type tierProbes struct {
	// API says whether host's Hermes answers GET /v1/placement over the tailnet.
	API func(ctx context.Context, host string) bool
	// Ping is tailscale ping of host's tailnet address.
	Ping func(ctx context.Context, host string) bool
	// Reach asks witness w whether it reaches host (GET /v1/reach).
	Reach func(ctx context.Context, w, host string) bool
	// Internet says whether this host reaches the internet itself: it can read the group's DNS target with its own token (anything answering on
	// the internet when the group has none).
	Internet func(ctx context.Context) bool
}

// liveTierProbes are the real ones, for group as decided from self.
func liveTierProbes(m *manifest.Manifest, group, home string) tierProbes {
	client := &http.Client{Timeout: 5 * time.Second}
	target := m.DNS.GroupTarget(group)
	return tierProbes{
		API: func(ctx context.Context, host string) bool {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerBase(m.Hosts[host])+"/v1/placement", nil)
			if err != nil {
				return false
			}
			resp, err := client.Do(req)
			if err != nil {
				return false
			}
			resp.Body.Close()
			return resp.StatusCode == http.StatusOK
		},
		Ping: func(ctx context.Context, host string) bool {
			return failover.TailscalePing(ctx, m.Hosts[host].Tailnet) == nil
		},
		Reach: func(ctx context.Context, w, host string) bool {
			ok, err := askReach(ctx, &http.Client{Timeout: 10 * time.Second}, m, w, host)
			return err == nil && ok
		},
		Internet: func(ctx context.Context) bool {
			if target == "" {
				return anyAnswers(ctx, internetTargets)
			}
			_, err := (executor.CloudflareDNS{Token: edgeTokenFile(m, home), TTL: m.DNS.TargetTTL()}).Address(ctx, target)
			return err == nil
		},
	}
}

// canAct says whether a decider before this one could still act (D1): its Hermes answers, or tailscale ping reaches it, or a witness does. Only
// when all three say no is it taken as unable to act. The witnesses are every other host but this one and the home.
func (p tierProbes) canAct(ctx context.Context, m *manifest.Manifest, group, self, host string) bool {
	var witnesses []string
	for h := range m.Hosts {
		if h != self && h != host && h != m.FailoverGroups[group].Home && m.Hosts[h].ServesAPI() {
			witnesses = append(witnesses, h)
		}
	}
	sort.Strings(witnesses)
	yes := make(chan bool, 2+len(witnesses))
	var wg sync.WaitGroup
	try := func(f func() bool) {
		wg.Add(1)
		go func() { defer wg.Done(); yes <- f() }()
	}
	try(func() bool { return p.API(ctx, host) })
	try(func() bool { return p.Ping(ctx, host) })
	for _, w := range witnesses {
		try(func() bool { return p.Reach(ctx, w, host) })
	}
	wg.Wait()
	close(yes)
	for y := range yes {
		if y {
			return true
		}
	}
	return false
}

// tierFor is Live.Tier for self, one of group's deciders (docs/rollout/second-backup.md): whether this host's own marker was superseded (D3, read from marker, its
// path), the owner from this host's placement, and, for a decider after the first, whether each one before it can act and whether this host
// reaches the internet. The probes run only when the answer is not already known.
func tierFor(m *manifest.Manifest, group, self, marker string, db *state.DB, p tierProbes) func(context.Context, failover.State, bool) (held, ahead bool, why string) {
	ds := m.Deciders(group)
	i := slices.Index(ds, self)
	home := m.FailoverGroups[group].Home
	return func(ctx context.Context, st failover.State, drill bool) (bool, bool, string) {
		f := failover.TierFacts{Self: self, Home: home, Promoted: st.Promoted, Drill: drill}
		if b, err := os.ReadFile(marker); err == nil {
			f.Superseded = executor.MarkerSuperseded(b)
		}
		if places, err := db.Placements(ctx); err == nil {
			f.Owner = places[group].Owner
		}
		if held, ahead, why := failover.Tier(f); held || f.Promoted || f.Owner == self || drill || i <= 0 {
			return held, ahead, why
		}
		for _, h := range ds[:i] {
			f.Ahead = append(f.Ahead, failover.Ahead{Host: h, CanAct: p.canAct(ctx, m, group, self, h)})
		}
		f.Internet = p.Internet(ctx)
		return failover.Tier(f)
	}
}

// askOnlyFor is Live.AskOnly for self when it is a decider after the first (nil for the first): how far its copy of each of the group's
// services lagged the home when the home went down, from the replica's runs here (docs/rollout/second-backup.md, D2). Each subject the replica has run for in the
// last week must have an install no later than that; the oldest of those installs is the copy's. One with none, or older than copyLag, makes the
// promotion a person's.
func askOnlyFor(m *manifest.Manifest, group, self string, db *state.DB, now func() time.Time) func(context.Context, failover.State) string {
	if slices.Index(m.Deciders(group), self) <= 0 {
		return nil
	}
	return func(ctx context.Context, st failover.State) string {
		down := st.DownSince
		if down.IsZero() {
			down = now()
		}
		var oldest time.Time
		for _, id := range m.GroupServices(group) {
			runs, err := db.ReplicaRuns(ctx, id, "", down.Add(-7*24*time.Hour), 1000)
			if err != nil {
				return "its copy's installs could not be read here: " + err.Error()
			}
			installed := map[string]time.Time{} // subject -> its newest install before the home went down
			if s := m.Services[id]; s.Replica != nil && s.Replica.Install {
				for _, part := range s.ReplicaSubjects() {
					installed[part] = time.Time{}
				}
			}
			for _, r := range runs { // newest first
				if _, ok := installed[r.Subject]; !ok {
					installed[r.Subject] = time.Time{}
				}
				if t := installed[r.Subject]; t.IsZero() && r.Verdict == state.VerdictInstalled && !r.Started.After(down) {
					installed[r.Subject] = r.Started
				}
			}
			if len(installed) == 0 {
				return fmt.Sprintf("no install of %s's copy is recorded here", id)
			}
			subs := make([]string, 0, len(installed))
			for sub := range installed {
				subs = append(subs, sub)
			}
			sort.Strings(subs)
			for _, sub := range subs {
				t := installed[sub]
				if t.IsZero() {
					return fmt.Sprintf("no install of %s's copy (%s) is recorded here", id, sub)
				}
				if oldest.IsZero() || t.Before(oldest) {
					oldest = t
				}
			}
		}
		if lag := down.Sub(oldest); !oldest.IsZero() && lag > copyLag {
			return fmt.Sprintf("its copy is %d min behind", int(lag/time.Minute))
		}
		return ""
	}
}
