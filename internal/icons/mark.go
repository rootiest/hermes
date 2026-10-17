// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var commitRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// Marker makes deployment records for the targets that cannot be read back (record: true) on this host.
type Marker struct {
	M     *manifest.Manifest
	Self  string
	State *state.DB
	Fetch *Fetcher
	Now   func() time.Time
	// Git runs `git -C dir args...` and returns its stdout; exec unless a test replaces it.
	Git func(ctx context.Context, dir string, args ...string) ([]byte, error)
}

func (mk *Marker) now() time.Time {
	if mk.Now != nil {
		return mk.Now()
	}
	return time.Now()
}

func (mk *Marker) git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if mk.Git != nil {
		return mk.Git(ctx, dir, args...)
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, err
	}
	return out, nil
}

// RecordTarget is a record: true target of a service on this host.
type RecordTarget struct {
	Service string
	Source  string
}

// RecordTargets lists this host's record targets, sorted by service then source, optionally of one service.
func (mk *Marker) RecordTargets(service string) []RecordTarget {
	var out []RecordTarget
	for id, s := range mk.M.Services {
		if service != "" && id != service {
			continue
		}
		for _, t := range s.IconTargets {
			if t.Record && s.IconHost(t) == mk.Self {
				out = append(out, RecordTarget{id, t.Source})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Source < out[j].Source
	})
	return out
}

// resolve checks that service/source is a record target on this host. An empty source is allowed when the service has exactly one.
func (mk *Marker) resolve(service, source string) (RecordTarget, error) {
	if _, ok := mk.M.Services[service]; !ok {
		return RecordTarget{}, fmt.Errorf("no service %q in the manifest", service)
	}
	ts := mk.RecordTargets(service)
	switch {
	case len(ts) == 0:
		return RecordTarget{}, fmt.Errorf("%s has no record: true icon target on %s (a verified target needs no record)", service, mk.Self)
	case source == "" && len(ts) == 1:
		return ts[0], nil
	case source == "":
		var names []string
		for _, t := range ts {
			names = append(names, t.Source)
		}
		return RecordTarget{}, fmt.Errorf("%s has several record targets on %s; say which with --target: %s", service, mk.Self, strings.Join(names, ", "))
	}
	for _, t := range ts {
		if t.Source == source {
			return t, nil
		}
	}
	return RecordTarget{}, fmt.Errorf("%s has no record target %q on %s", service, source, mk.Self)
}

// hashAt is the hash of the source file as it was at a commit, from a local checkout of rootiest-icons when one is given (no network), else from Gitea.
func (mk *Marker) hashAt(ctx context.Context, source, commit, checkout string) (string, error) {
	if checkout == "" {
		return mk.Fetch.HashAt(ctx, source, commit)
	}
	b, err := mk.git(ctx, checkout, "show", commit+":icons/"+source)
	if err != nil {
		return "", err
	}
	if len(b) > MaxFileBytes {
		return "", fmt.Errorf("%s at %.8s is larger than %d bytes", source, commit, MaxFileBytes)
	}
	return Sum(b), nil
}

// Mark records that service's deployment of source was made from the file as of commit (empty: the file's newest commit upstream), now.
func (mk *Marker) Mark(ctx context.Context, service, source, commit, checkout, note string) (state.IconRecord, error) {
	t, err := mk.resolve(service, source)
	if err != nil {
		return state.IconRecord{}, err
	}
	if commit == "" {
		c, err := mk.Fetch.LastCommit(ctx, t.Source)
		if err != nil {
			return state.IconRecord{}, fmt.Errorf("the newest commit of %s: %w (give --commit)", t.Source, err)
		}
		commit = c.SHA
	}
	if !commitRE.MatchString(commit) {
		return state.IconRecord{}, fmt.Errorf("--commit must be a hex commit id (7 to 64 characters), got %q", commit)
	}
	hash, err := mk.hashAt(ctx, t.Source, commit, checkout)
	if err != nil {
		return state.IconRecord{}, fmt.Errorf("%s at %.8s: %w", t.Source, commit, err)
	}
	r := state.IconRecord{Service: t.Service, Source: t.Source, SHA256: hash, SourceCommit: commit, DeployedAt: mk.now(), Note: note}
	return r, mk.State.PutIconRecord(ctx, r)
}

// BaselineResult is what Baseline did for one target.
type BaselineResult struct {
	Service, Source string
	Record          *state.IconRecord // the record made, or the one that was already there
	Skipped         string            // why nothing was made (a record exists)
	Err             error
}

// Baseline records every record target on this host as having been current at asOf: the file as it was at the last commit that touched it at or before
// that moment, not as it is now, so an icon edited after asOf correctly reads stale. A target that already has a record is left alone unless force.
func (mk *Marker) Baseline(ctx context.Context, asOf time.Time, force bool, note string) []BaselineResult {
	var out []BaselineResult
	for _, t := range mk.RecordTargets("") {
		res := BaselineResult{Service: t.Service, Source: t.Source}
		old, err := mk.State.IconRecord(ctx, t.Service, t.Source)
		if err != nil {
			res.Err = err
			out = append(out, res)
			continue
		}
		if old != nil && !force {
			res.Record, res.Skipped = old, "already has a record"
			out = append(out, res)
			continue
		}
		c, err := mk.Fetch.CommitAt(ctx, t.Source, asOf)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				err = fmt.Errorf("did not exist at %s (no commit of it at or before then)", asOf.UTC().Format(time.RFC3339))
			}
			res.Err = err
			out = append(out, res)
			continue
		}
		hash, err := mk.Fetch.HashAt(ctx, t.Source, c.SHA)
		if err != nil {
			res.Err = fmt.Errorf("%s at %.8s: %w", t.Source, c.SHA, err)
			out = append(out, res)
			continue
		}
		r := state.IconRecord{Service: t.Service, Source: t.Source, SHA256: hash, SourceCommit: c.SHA, DeployedAt: asOf.UTC(), Note: note}
		if err := mk.State.PutIconRecord(ctx, r); err != nil {
			res.Err = err
		} else {
			res.Record = &r
		}
		out = append(out, res)
	}
	return out
}
