// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"cmp"
	"context"
	"encoding/json"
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
	"git.rootiest.dev/rootiest/hermes/internal/placement"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// copyLag is how far behind the home a later decider's copy may be, when the home went down, for it to promote without a person (docs/rollout/second-backup.md, D2).
const copyLag = 30 * time.Minute

// tierProbes are what a decider asks about the deciders before it and the internet; variables for the tests.
type tierProbes struct {
	// API says whether host's Hermes answers GET /v1/placement over the tailnet, and whether it says that it decides the group.
	API func(ctx context.Context, host string) (bool, failover.Decides)
	// Ping is tailscale ping of host's tailnet address.
	Ping func(ctx context.Context, host string) bool
	// Reach asks witness w whether it reaches host (GET /v1/reach).
	Reach func(ctx context.Context, w, host string) bool
	// Heard asks witness w when it last heard host's Hermes about the group's marker; false when w does not answer or never heard it.
	Heard func(ctx context.Context, w, host string) (ago time.Duration, ok bool)
	// Home says whether the group's DNS target points at the home; false also when it cannot be read or the group has none.
	Home func(ctx context.Context) bool
	// Internet says whether this host reaches the internet itself: it can read the group's DNS target with its own token (anything answering on
	// the internet when the group has none).
	Internet func(ctx context.Context) bool
}

// liveTierProbes are the real ones, for group as decided from self.
func liveTierProbes(m *manifest.Manifest, group, home string) tierProbes {
	client := &http.Client{Timeout: 5 * time.Second}
	target := m.DNS.GroupTarget(group)
	where := func(ctx context.Context) (string, error) {
		return (executor.CloudflareDNS{Token: edgeTokenFile(m, home), TTL: m.DNS.TargetTTL()}).Address(ctx, target)
	}
	return tierProbes{
		API: func(ctx context.Context, host string) (bool, failover.Decides) {
			return askDecides(ctx, m, client, host, group)
		},
		Heard: func(ctx context.Context, w, host string) (time.Duration, bool) {
			v, err := askView(ctx, m, client, w, false)
			if err != nil {
				return 0, false
			}
			return heardAgo(v, group, host)
		},
		Home: func(ctx context.Context) bool {
			if target == "" {
				return false
			}
			now, err := where(ctx)
			return err == nil && now != "" && now == m.Hosts[m.FailoverGroups[group].Home].Public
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
			_, err := where(ctx)
			return err == nil
		},
	}
}

// askDecides asks host's Hermes whether it decides group. Any HTTP answer is an answer, an error too: a Hermes that says nothing of what it decides is
// taken to decide.
func askDecides(ctx context.Context, m *manifest.Manifest, client *http.Client, host, group string) (bool, failover.Decides) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerBase(m.Hosts[host])+"/v1/placement", nil)
	if err != nil {
		return false, failover.DecidesUnsaid
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, failover.DecidesUnsaid
	}
	defer resp.Body.Close()
	var v placement.View
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&v) != nil || v.Host != host {
		return true, failover.DecidesUnsaid
	}
	return true, decidesOf(v, group)
}

// decidesOf is what a host's answer says of whether it decides group. The group's next decider and its home's self-fence read it alike: were they to
// differ, the one could promote while the other keeps the home's copies running.
func decidesOf(v placement.View, group string) failover.Decides {
	switch {
	case v.Decides == nil:
		return failover.DecidesUnsaid
	case slices.Contains(v.Decides, group):
		return failover.DecidesYes
	}
	return failover.DecidesNo
}

// heardAgo is how long before a witness's answer it last heard host about the group's marker, by its own clock.
func heardAgo(v placement.View, group, host string) (time.Duration, bool) {
	for _, g := range v.Groups {
		if g.Name != group {
			continue
		}
		for _, w := range g.Words {
			if w.Host == host {
				return v.TakenAt.Sub(w.Heard), true
			}
		}
	}
	return 0, false
}

// look is what self finds of host, a decider before it, all asked at once. The witnesses are every other host but this one and the home. silent is
// how long its Hermes has been silent when it is silent now.
func (p tierProbes) look(ctx context.Context, m *manifest.Manifest, group, self, host string, silent func(answers bool) time.Duration) failover.Seen {
	var witnesses []string
	for h := range m.Hosts {
		if h != self && h != host && h != m.FailoverGroups[group].Home && m.Hosts[h].ServesAPI() {
			witnesses = append(witnesses, h)
		}
	}
	sort.Strings(witnesses)
	var s failover.Seen
	reached := make([]bool, len(witnesses))
	var wg sync.WaitGroup
	wg.Go(func() { s.Answers, s.Decides = p.API(ctx, host) })
	wg.Go(func() { s.Pings = p.Ping(ctx, host) })
	for i, w := range witnesses {
		wg.Go(func() { reached[i] = p.Reach(ctx, w, host) })
	}
	wg.Wait()
	s.Reached = slices.Contains(reached, true)
	if s.Silent = silent(s.Answers); s.Silent < failover.SilentFor {
		return s
	}
	// silent to this host for long: is it to the others, and has nothing of the group moved? A promotion points the target before it starts a copy
	lately, said := false, false
	for _, w := range witnesses {
		if ago, ok := p.Heard(ctx, w, host); ok {
			said, lately = true, lately || ago < failover.SilentFor
		}
	}
	s.Sign = lately || !said || !p.Home(ctx)
	return s
}

// tierFor is Live.Tier for self, one of group's deciders (docs/rollout/second-backup.md): whether this host's own marker was superseded (D3, read from marker, its
// path), the owner from this host's placement, and, for a decider after the first, whether each one before it can act (failover.Judge) and whether this host
// reaches the internet. The probes run only when the answer is not already known. silent says, of the last run, why a promotion must be a person's: a
// decider before this one whose machine is up and whose Hermes is silent.
func tierFor(m *manifest.Manifest, group, self, marker string, db *state.DB, p tierProbes, now func() time.Time) (
	tier func(context.Context, failover.State, bool) (held, ahead bool, why string), silent func() string) {
	ds := m.Deciders(group)
	i := slices.Index(ds, self)
	home := m.FailoverGroups[group].Home
	since := map[string]time.Time{} // when each one's Hermes was first found silent, at every look since
	why := ""
	tier = func(ctx context.Context, st failover.State, drill bool) (bool, bool, string) {
		why = ""
		f := failover.TierFacts{Self: self, Home: home, Promoted: st.Promoted, Drill: drill}
		if b, err := os.ReadFile(marker); err == nil {
			f.Superseded = executor.MarkerSuperseded(b)
		}
		if places, err := db.Placements(ctx); err == nil {
			f.Owner = places[group].Owner
		}
		if held, ahead, why := failover.Tier(f); held || f.Promoted || f.Owner == self || drill || i <= 0 {
			clear(since) // nobody is looked at this run
			return held, ahead, why
		}
		for _, h := range ds[:i] {
			a := failover.Judge(h, p.look(ctx, m, group, self, h, func(answers bool) time.Duration {
				if answers {
					delete(since, h)
					return 0
				}
				if since[h].IsZero() {
					since[h] = now()
				}
				return now().Sub(since[h])
			}))
			why = cmp.Or(why, a.Silent)
			f.Ahead = append(f.Ahead, a)
		}
		f.Internet = p.Internet(ctx)
		return failover.Tier(f)
	}
	return tier, func() string { return why }
}

// askOnlyFor is Live.AskOnly for self when it is a decider after the first (nil for the first): how far its copy of each of the group's
// services lagged the home when the home went down, from the replica's runs here (docs/rollout/second-backup.md, D2). Each subject the replica has run for in the
// last week must have an install no later than that; the oldest of those installs is the copy's. One with none, or older than copyLag, makes the
// promotion a person's. So does a decider before this one that may still be there (silent, tierFor's).
func askOnlyFor(m *manifest.Manifest, group, self string, db *state.DB, silent func() string, now func() time.Time) func(context.Context, failover.State) string {
	if slices.Index(m.Deciders(group), self) <= 0 {
		return nil
	}
	return func(ctx context.Context, st failover.State) string {
		if why := silent(); why != "" {
			return why
		}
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
