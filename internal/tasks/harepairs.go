// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// HARepairs re-ignores Home Assistant Repairs issues that Supervisor raises again after every restart on a host it does not support (MA, a Supervised
// install on Debian 13: hassio/unsupported_system_os and _software). Each run lists the issues and ignores the active ones named in Ignore that are
// not ignored yet. It touches nothing else in Repairs.
//
// Home Assistant not answering (restarting, still starting) is a note, not a failure: the next run catches up. A refused token or a refused ignore
// fails the run, so it shows in /problems.
type HARepairs struct {
	URL       string   // Home Assistant's base URL
	TokenFile string   // absolute path of the token file, read on every run
	Ignore    []string // domain/issue_id
}

func (HARepairs) Name() string { return "ha-repairs" }

// HARepairsFrom builds the task from its manifest settings, resolving the token file against home.
func HARepairsFrom(c manifest.HARepairsConfig, home string) *HARepairs {
	t := &HARepairs{URL: c.URL, TokenFile: c.TokenFile, Ignore: append([]string(nil), c.Ignore...)}
	if t.URL == "" {
		t.URL = manifest.DefaultHARepairsURL
	}
	t.URL = strings.TrimSuffix(t.URL, "/")
	if t.TokenFile == "" {
		t.TokenFile = manifest.DefaultHARepairsTokenFile
	}
	t.TokenFile = composePath(home, t.TokenFile)
	return t
}

// errHAUnreachable carries why Home Assistant could not be asked, for a note.
type errHAUnreachable struct{ err error }

func (e errHAUnreachable) Error() string { return "Home Assistant did not answer: " + e.err.Error() }

// session signs in and lists the issues. An error is either errHAUnreachable or a reason to fail the run.
func (t *HARepairs) session(ctx context.Context) (*hass.Session, []hass.Issue, error) {
	tok, err := hass.ReadToken(t.TokenFile)
	if err != nil {
		return nil, nil, fmt.Errorf("the access token: %w", err)
	}
	s, err := hass.Connect(ctx, t.URL, tok)
	if err == nil {
		var issues []hass.Issue
		if issues, err = s.ListIssues(); err == nil {
			return s, issues, nil
		}
		s.Close()
	}
	if hass.Unreachable(err) {
		return nil, nil, errHAUnreachable{err}
	}
	return nil, nil, err
}

// wanted is the issues to ignore now: active, not ignored, named in Ignore.
func (t *HARepairs) wanted(issues []hass.Issue) map[string]hass.Issue {
	names := map[string]bool{}
	for _, k := range t.Ignore {
		names[k] = true
	}
	out := map[string]hass.Issue{}
	for _, is := range issues {
		if names[is.Key()] && is.Active && !is.Ignored {
			out[is.Key()] = is
		}
	}
	return out
}

func (t *HARepairs) Plan(ctx context.Context) (Plan, error) {
	s, issues, err := t.session(ctx)
	var u errHAUnreachable
	if errors.As(err, &u) {
		return Plan{Note: u.Error()}, nil
	}
	if err != nil {
		return Plan{}, err
	}
	s.Close()
	w := t.wanted(issues)
	var items []Item
	for k, is := range w {
		reason := "raised again by Supervisor"
		if is.Severity != "" {
			reason += " (" + is.Severity + ")"
		}
		items = append(items, Item{Kind: "repairs-issue", ID: k, Reason: reason})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	note := fmt.Sprintf("%d issue(s) in Repairs, none to ignore", len(issues))
	if len(items) > 0 {
		note = fmt.Sprintf("%d issue(s) in Repairs, %d to ignore", len(issues), len(items))
	}
	return Plan{Items: items, Note: note}, nil
}

func (t *HARepairs) Apply(ctx context.Context, p Plan) ([]Outcome, error) {
	s, issues, err := t.session(ctx)
	var u errHAUnreachable
	if errors.As(err, &u) {
		// Gone between the plan and now (a restart): nothing was changed, and the next run tries again.
		out := make([]Outcome, len(p.Items))
		for i := range out {
			out[i] = Outcome{State: state.ItemSkipped, Err: u.Error()}
		}
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer s.Close()
	w := t.wanted(issues)
	out := make([]Outcome, len(p.Items))
	for i, it := range p.Items {
		is, ok := w[it.ID]
		if !ok {
			out[i] = Outcome{State: state.ItemSkipped, Err: "no longer active, or already ignored"}
			continue
		}
		if err := s.IgnoreIssue(is.Domain, is.IssueID); err != nil {
			st := state.ItemFailed
			if hass.Unreachable(err) {
				st = state.ItemSkipped // the connection went (a restart): nothing refused it
			}
			out[i] = Outcome{State: st, Err: err.Error()}
			continue
		}
		out[i] = Outcome{State: state.ItemDone}
	}
	return out, nil
}
