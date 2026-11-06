// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// SourcesFor lists the distinct source files of the icon targets this host carries, sorted.
func SourcesFor(m *manifest.Manifest, self string) []string {
	set := map[string]bool{}
	for _, s := range m.Services {
		for _, t := range s.IconTargets {
			if s.IconHost(t) == self {
				set[t.Source] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for src := range set {
		out = append(out, src)
	}
	sort.Strings(out)
	return out
}

// Tracker keeps the cache of what rootiest-icons says about the files this host's services use.
type Tracker struct {
	State   *state.DB
	Fetcher *Fetcher
	Sources func() []string
	Now     func() time.Time
	Logf    func(format string, args ...any)

	mu      sync.Mutex
	lastErr map[string]error // the last failed fetch of each source; cleared by a good one
	lastRun time.Time
}

func (t *Tracker) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Tracker) logf(format string, args ...any) {
	if t.Logf != nil {
		t.Logf(format, args...)
	}
}

// Refresh fetches every source once. A fetch that fails (the network, the server) keeps what is cached and is remembered in Errors: nothing is ever marked
// stale or missing because rootiest-icons could not be reached. Only a clear "not there" answer marks a file missing.
func (t *Tracker) Refresh(ctx context.Context) {
	errs := map[string]error{}
	var commitFails int
	var commitErr error
	for _, src := range t.Sources() {
		if ctx.Err() != nil {
			return
		}
		cerr, err := t.refreshOne(ctx, src)
		if err != nil {
			errs[src] = err
			t.logf("hermes: icons: %s: %v (keeping what is cached)", src, err)
		}
		if cerr != nil {
			commitFails++
			commitErr = cerr
		}
	}
	// A commit only explains a finding, so it is one line per refresh, not one per file: it is how a missing or wrong Gitea token shows.
	if commitFails > 0 {
		t.logf("hermes: icons: the newest commit of %d file(s) is unknown, e.g. %v", commitFails, commitErr)
	}
	t.mu.Lock()
	t.lastErr, t.lastRun = errs, t.now()
	t.mu.Unlock()
}

// refreshOne fetches one source. commitErr is a failed commit lookup, which leaves the commit unknown but fails nothing.
func (t *Tracker) refreshOne(ctx context.Context, src string) (commitErr, err error) {
	now := t.now()
	hash, err := t.Fetcher.Hash(ctx, src)
	if errors.Is(err, ErrNotFound) {
		return nil, t.State.MarkUpstreamMissing(ctx, src, now)
	}
	if err != nil {
		return nil, err
	}
	prev, err := t.State.Upstream(ctx, src)
	if err != nil {
		return nil, err
	}
	u := state.Upstream{Source: src, SHA256: hash, FetchedAt: now}
	c, cerr := t.Fetcher.LastCommit(ctx, src)
	if cerr != nil && !errors.Is(cerr, ErrNotFound) {
		commitErr = cerr
	}
	switch {
	case cerr == nil:
		u.Commit, u.CommitDate, u.CommitMsg = c.SHA, c.Date, c.Message
	case prev != nil && prev.SHA256 == hash:
		// Gitea could not be asked, but the file has not changed since the commit we already know of.
		u.Commit, u.CommitDate, u.CommitMsg = prev.Commit, prev.CommitDate, prev.CommitMsg
	}
	// else: the file changed (or is new) and its commit is not known yet; the hash is what staleness is judged by, the commit only explains it.
	return commitErr, t.State.SetUpstream(ctx, u)
}

// Errors is the last failed fetch per source since the last Refresh, and when that Refresh ended (zero before the first).
func (t *Tracker) Errors() (map[string]error, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]error, len(t.lastErr))
	for k, v := range t.lastErr {
		out[k] = v
	}
	return out, t.lastRun
}

// Run refreshes after delay and then every interval, until ctx ends.
func (t *Tracker) Run(ctx context.Context, delay, interval time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			t.Refresh(ctx)
			timer.Reset(interval)
		}
	}
}
