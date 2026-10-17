// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"sort"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Codes of the drift findings icons produce. They are drift, not /problems lines: a stale icon is not an outage.
const (
	CodeStale           = "icon-stale"            // warn: the deployed bytes (or the recorded deployment) differ from upstream
	CodeUnreadable      = "icon-unreadable"       // warn: a verify target could not be read
	CodeUnrecorded      = "icon-unrecorded"       // info: a record target with no deployment record
	CodeUntracked       = "icon-untracked"        // info: a service with a logo that lists no target and no reason
	CodeMissingUpstream = "icon-missing-upstream" // error: the source file is not in rootiest-icons
)

// States of one target.
const (
	StateCurrent         = "current"
	StateStale           = "stale"
	StateUnreadable      = "unreadable"
	StateUnrecorded      = "unrecorded"
	StateMissingUpstream = "missing-upstream"
	StatePending         = "pending" // upstream not fetched yet: nothing can be said
)

// Finding is one drift finding.
type Finding struct {
	Severity string `json:"severity"` // info, warn or error: the catalog's severities
	Code     string `json:"code"`
	Service  string `json:"service"`
	Message  string `json:"message"`
}

// TargetStatus is what is known about one icon target on this host.
type TargetStatus struct {
	Service string `json:"service"`
	Source  string `json:"source"`
	Way     string `json:"way"`   // file, container, url or record
	Where   string `json:"where"` // the file, "container:path", the URL; the record's note for a record
	State   string `json:"state"`
	Detail  string `json:"detail,omitempty"`
	// Deployed is the SHA-256 of what is deployed (read, or recorded); Upstream the SHA-256 it is compared with.
	Deployed string `json:"deployed,omitempty"`
	Upstream string `json:"upstream,omitempty"`
}

// Report is the state of every icon target of this host's services.
type Report struct {
	Host      string         `json:"host"`
	Targets   []TargetStatus `json:"targets"`
	Untracked []string       `json:"untracked"` // services with a logo and neither targets nor a reason
	Findings  []Finding      `json:"findings"`
}

// Reader reads the deployed bytes of a verify target. Docker may be nil, which makes container targets unreadable.
type Reader struct {
	Home   string
	Docker dockeract.API
	HTTP   *http.Client
}

func (r Reader) httpClient() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

// Read returns the bytes a verify target points at, at most MaxFileBytes.
func (r Reader) Read(ctx context.Context, v manifest.IconVerify) ([]byte, error) {
	switch {
	case v.File != "":
		p := v.File
		if !path.IsAbs(p) {
			p = path.Join(r.Home, p)
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", p)
		}
		return read(f)
	case v.Container != "":
		if r.Docker == nil {
			return nil, errors.New("Docker is not available here")
		}
		return r.Docker.ReadFile(ctx, v.Container, v.Path, MaxFileBytes)
	case v.URL != "":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.URL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "hermes-icons")
		resp, err := r.httpClient().Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("%s: %s", v.URL, resp.Status)
		}
		return read(resp.Body)
	}
	return nil, errors.New("nothing to read")
}

// Evaluator judges the icon targets of the services this host carries.
type Evaluator struct {
	M     *manifest.Manifest
	Self  string
	State *state.DB
	Read  Reader
}

func day(t time.Time) string { return t.UTC().Format("2006-01-02") }

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// upstreamChange says what changed upstream, as precisely as is known.
func upstreamChange(u *state.Upstream) string {
	if u.Commit == "" {
		return "its upstream file has changed"
	}
	s := fmt.Sprintf("it changed in %s on %s", short(u.Commit), day(u.CommitDate))
	if u.CommitMsg != "" {
		s += " (" + u.CommitMsg + ")"
	}
	return s
}

// Evaluate reads every target now and compares it with what is cached about its source file. Nothing is fetched here; the Tracker keeps the cache.
func (e *Evaluator) Evaluate(ctx context.Context) (*Report, error) {
	rep := &Report{Host: e.Self, Targets: []TargetStatus{}, Untracked: []string{}, Findings: []Finding{}}
	add := func(sev, code, service, format string, a ...any) {
		rep.Findings = append(rep.Findings, Finding{Severity: sev, Code: code, Service: service, Message: fmt.Sprintf(format, a...)})
	}
	ids := make([]string, 0, len(e.M.Services))
	for id := range e.M.Services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := e.M.Services[id]
		if len(s.IconTargets) == 0 {
			if s.Logo != "" && s.Logo != manifest.NoLogo && s.IconsUntracked == "" && s.IconHost(manifest.IconTarget{}) == e.Self {
				rep.Untracked = append(rep.Untracked, id)
				add("info", CodeUntracked, id, "%s has the logo %s but lists no icon_targets (and no icons_untracked reason)", id, s.Logo)
			}
			continue
		}
		for _, t := range s.IconTargets {
			if s.IconHost(t) != e.Self {
				continue
			}
			ts, err := e.target(ctx, id, t, add)
			if err != nil {
				return nil, err
			}
			rep.Targets = append(rep.Targets, ts)
		}
	}
	return rep, nil
}

func (e *Evaluator) target(ctx context.Context, id string, t manifest.IconTarget, add func(sev, code, service, format string, a ...any)) (TargetStatus, error) {
	ts := TargetStatus{Service: id, Source: t.Source, State: StateCurrent}
	var where string
	switch v := t.Verify; {
	case t.Record:
		ts.Way, ts.Where = "record", t.Note
	case v.File != "":
		ts.Way, ts.Where = "file", v.File
	case v.Container != "":
		ts.Way, ts.Where = "container", v.Container+":"+v.Path
	default:
		ts.Way, ts.Where = "url", v.URL
	}
	where = ts.Where
	up, err := e.State.Upstream(ctx, t.Source)
	if err != nil {
		return ts, err
	}

	// What is deployed: read it, or look up the record.
	var deployed string
	var rec *state.IconRecord
	if t.Record {
		if rec, err = e.State.IconRecord(ctx, id, t.Source); err != nil {
			return ts, err
		}
		if rec != nil {
			deployed = rec.SHA256
		}
	} else if b, rerr := e.Read.Read(ctx, *t.Verify); rerr != nil {
		ts.State, ts.Detail = StateUnreadable, rerr.Error()
		add("warn", CodeUnreadable, id, "cannot read %s of %s (%s): %v", where, id, t.Source, rerr)
	} else {
		deployed = Sum(b)
	}
	ts.Deployed = deployed

	switch {
	case up != nil && !up.MissingSince.IsZero():
		ts.State = StateMissingUpstream
		ts.Detail = "first found missing " + day(up.MissingSince)
		add("error", CodeMissingUpstream, id, "%s (used by %s) is not in rootiest-icons any more (first found missing %s)", t.Source, id, day(up.MissingSince))
		return ts, nil
	case ts.State == StateUnreadable:
		return ts, nil
	case t.Record && rec == nil:
		ts.State = StateUnrecorded
		add("info", CodeUnrecorded, id, "%s of %s on %s is a record target with no deployment record (hermes icons mark)", t.Source, id, e.Self)
		return ts, nil
	case up == nil || up.SHA256 == "":
		ts.State, ts.Detail = StatePending, "upstream not fetched yet"
		return ts, nil
	}
	ts.Upstream = up.SHA256
	if deployed == up.SHA256 {
		return ts, nil
	}
	ts.State = StateStale
	if t.Record {
		ts.Detail = fmt.Sprintf("recorded from %s on %s; %s", short(rec.SourceCommit), day(rec.DeployedAt), upstreamChange(up))
		add("warn", CodeStale, id, "%s of %s on %s was deployed from commit %s (%s); %s", t.Source, id, e.Self, short(rec.SourceCommit), day(rec.DeployedAt), upstreamChange(up))
		return ts, nil
	}
	ts.Detail = upstreamChange(up)
	add("warn", CodeStale, id, "%s in %s: %s on %s differs from upstream; %s", t.Source, id, where, e.Self, upstreamChange(up))
	return ts, nil
}
