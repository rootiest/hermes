// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package placement says which host serves each failover group (docs/m4.md, M4a). Until the controller decides, placement is derived: a group is
// served by its home, unless its first backup has its promoted marker (the file the bash failover scripts write when they promote it). Every host
// asks the first backups about their markers and keeps the last answer, so a host that stops answering is remembered as it was (fail static).
package placement

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// StaleAfter is how old a host's last answer may be before the groups it decides are marked stale.
const StaleAfter = 5 * time.Minute

// Service is a member of a group.
type Service struct {
	ID      string `json:"id"`
	Adopted bool   `json:"adopted,omitempty"` // it names no group; the adoption rule put it here (docs/m4.md, decision 1)
}

// Group is one failover group and who serves it.
type Group struct {
	Name    string   `json:"name"`
	Home    string   `json:"home"`
	Backups []string `json:"backups"`
	Decider string   `json:"decider"`
	// Owner serves the group; "" when nothing has been heard yet.
	Owner    string    `json:"owner"`
	Promoted bool      `json:"promoted"` // the owner is not the home
	Epoch    int64     `json:"epoch"`
	Since    time.Time `json:"since"`
	Reason   string    `json:"reason"`
	// Heard is when the first backup last said whether it has its marker; Stale is set when that is longer ago than StaleAfter (or never).
	Heard    time.Time `json:"heard"`
	Stale    bool      `json:"stale,omitempty"`
	Services []Service `json:"services"`
}

// Uncovered is a service that names no group and would be adopted by Candidate, but has no copy on its first backup.
type Uncovered struct {
	ID        string `json:"id"`
	Candidate string `json:"candidate"`
}

// Marker is a host's own promoted marker.
type Marker struct {
	Path    string `json:"path"`
	Present bool   `json:"present"`
}

// GroupMarker is the promoted marker of one group this host is the first backup of (a host that is the first backup of two groups has two).
type GroupMarker struct {
	Group   string `json:"group"`
	Path    string `json:"path"`
	Present bool   `json:"present"`
}

// View is what GET /v1/placement answers and `hermes placement` prints.
type View struct {
	Host      string        `json:"host"`
	TakenAt   time.Time     `json:"taken_at"`
	Marker    *Marker       `json:"marker,omitempty"`  // this host's marker, when it has one (of the first group it is a first backup of: what a build that knew one per host asks for)
	Markers   []GroupMarker `json:"markers,omitempty"` // the marker of every group it is the first backup of, by group
	Groups    []Group       `json:"groups"`
	Uncovered []Uncovered   `json:"uncovered"`
}

// Derive works out every group's placement from the markers last heard (by group) and the placements recorded before, which give the epoch: it stays
// while the owner does and grows by one when the owner changes. A group whose first backup has never been heard from keeps its recorded owner.
func Derive(m *manifest.Manifest, markers map[string]state.GroupMarker, prev map[string]state.Placement, now time.Time) []Group {
	names := make([]string, 0, len(m.FailoverGroups))
	for n, g := range m.FailoverGroups {
		if !g.Drill { // a drill group's services are throwaway and its marker is its own: hosts report only their promoted_marker
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := []Group{}
	for _, name := range names {
		fg := m.FailoverGroups[name]
		g := Group{Name: name, Home: fg.Home, Backups: fg.Backups, Decider: m.Decider(name), Services: []Service{}}
		b := fg.Backups[0]
		marker := m.GroupMarker(name)
		mk, heard := markers[name]
		switch {
		case !heard:
			g.Reason = fmt.Sprintf("%s has not been heard from", b)
		case mk.Present:
			g.Owner, g.Reason = b, fmt.Sprintf("promoted: %s has %s", b, marker)
		default:
			g.Owner, g.Reason = fg.Home, fmt.Sprintf("at home: %s has no %s", b, marker)
		}
		g.Heard = mk.Seen                       // zero when never heard
		g.Stale = now.Sub(g.Heard) > StaleAfter // and so stale
		p := prev[name]
		switch {
		case g.Owner == "":
			g.Owner, g.Epoch, g.Since = p.Owner, p.Epoch, p.Since
		case p.Owner == g.Owner:
			g.Epoch, g.Since = p.Epoch, p.Since
		default:
			g.Epoch, g.Since = p.Epoch+1, now
		}
		g.Promoted = g.Owner != "" && g.Owner != fg.Home
		for _, id := range m.GroupServices(name) {
			g.Services = append(g.Services, Service{ID: id, Adopted: m.Membership(id).Adopted})
		}
		out = append(out, g)
	}
	return out
}

// uncovered lists the services the adoption rule leaves out for want of a copy.
func uncovered(m *manifest.Manifest) []Uncovered {
	ids := make([]string, 0, len(m.Services))
	for id := range m.Services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := []Uncovered{}
	for _, id := range ids {
		if mb := m.Membership(id); mb.Uncovered {
			out = append(out, Uncovered{ID: id, Candidate: mb.Candidate})
		}
	}
	return out
}

// Keeper keeps a host's placement: it asks the first backups about their markers, records the answers and the placements they give, and serves the
// view.
type Keeper struct {
	Self     string
	Manifest *manifest.Manifest
	Home     string // the promoted marker's path is relative to it
	DB       *state.DB
	// Peer asks another host whether it has the promoted marker of a group it is the first backup of.
	Peer func(ctx context.Context, host, group string) (bool, error)
	Now  func() time.Time
	Logf func(string, ...any)
}

func (k *Keeper) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

// OwnMarker is this host's promoted marker, read now; nil when the manifest gives it none. It is the marker of the group this host is the first backup
// of (the group's own `marker:` when it has one, else the host's promoted_marker), so a host that has only a group's own marker, as Prometheus has for
// group C, answers with it (a host that was only ever looked up by its own promoted_marker had no marker to read, and Refresh then dereferenced nil:
// found 2026-10-24, on the deploy of the Gitea pilot's manifest). A drill group's marker is its own and says nothing about the host.
func (k *Keeper) OwnMarker() *Marker {
	p := k.ownMarkerPath()
	if p == "" {
		return nil
	}
	full := p
	if !filepath.IsAbs(full) {
		full = filepath.Join(k.Home, full)
	}
	_, err := os.Stat(full)
	return &Marker{Path: p, Present: err == nil}
}

// ownMarkerPath is the marker of the first group, in name order, that is not a drill group and has this host as its first backup; the host's
// promoted_marker when there is none.
func (k *Keeper) ownMarkerPath() string {
	names := make([]string, 0, len(k.Manifest.FailoverGroups))
	for n, g := range k.Manifest.FailoverGroups {
		if !g.Drill && len(g.Backups) > 0 && g.Backups[0] == k.Self {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if p := k.Manifest.GroupMarker(n); p != "" {
			return p
		}
	}
	return k.Manifest.Hosts[k.Self].PromotedMarker
}

// groups are the groups whose markers say something: every group but a drill group (its marker is its own and its placement is left out), by name.
func (k *Keeper) groups() []string {
	var out []string
	for n, g := range k.Manifest.FailoverGroups {
		if !g.Drill && len(g.Backups) > 0 {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// groupMarker is a group's promoted marker on its first backup, read now when that is this host; nil when the manifest gives it none.
func (k *Keeper) groupMarker(group string) *GroupMarker {
	p := k.Manifest.GroupMarker(group)
	if p == "" {
		return nil
	}
	full := p
	if !filepath.IsAbs(full) {
		full = filepath.Join(k.Home, full)
	}
	_, err := os.Stat(full)
	return &GroupMarker{Group: group, Path: p, Present: err == nil}
}

// legacyMarker is the one marker a build from before group markers asked a host for, and used for every group the host backs up. It is only right when the
// host backs up one group, so a host that backs up two answers none: the old asker then has no word for either and keeps what it recorded (fail static),
// where it would have read the first group's marker as the second's.
func (k *Keeper) legacyMarker() *Marker {
	n := 0
	for _, name := range k.groups() {
		if k.Manifest.FailoverGroups[name].Backups[0] == k.Self {
			n++
		}
	}
	if n > 1 {
		return nil
	}
	return k.OwnMarker()
}

// ownMarkers are the markers of the groups this host is the first backup of, read now.
func (k *Keeper) ownMarkers() []GroupMarker {
	var out []GroupMarker
	for _, n := range k.groups() {
		if k.Manifest.FailoverGroups[n].Backups[0] == k.Self {
			if m := k.groupMarker(n); m != nil {
				out = append(out, *m)
			}
		}
	}
	return out
}

// Refresh asks each group's first backup about the group's marker (this host by reading the file), records what they said, and records every
// placement that changed. A host that does not answer is left as it was last heard; its error is returned with the others, after everything that
// could be recorded has been.
func (k *Keeper) Refresh(ctx context.Context) error {
	var errs []error
	for _, name := range k.groups() {
		h := k.Manifest.FailoverGroups[name].Backups[0]
		var present bool
		if h == k.Self {
			m := k.groupMarker(name)
			present = m != nil && m.Present // no marker configured: nothing can be promoted here
		} else {
			var err error
			if present, err = k.Peer(ctx, h, name); err != nil {
				errs = append(errs, fmt.Errorf("%s (group %s): %w", h, name, err))
				continue
			}
		}
		if err := k.DB.SetGroupMarker(ctx, state.GroupMarker{Group: name, Present: present, Seen: k.now()}); err != nil {
			return err
		}
	}
	markers, err := k.DB.GroupMarkers(ctx)
	if err != nil {
		return err
	}
	prev, err := k.DB.Placements(ctx)
	if err != nil {
		return err
	}
	for _, g := range Derive(k.Manifest, markers, prev, k.now()) {
		if prev[g.Name].Owner == g.Owner { // unchanged, or still nothing known
			continue
		}
		if err := k.DB.SetPlacement(ctx, state.Placement{Group: g.Name, Owner: g.Owner, Epoch: g.Epoch, Since: g.Since, Reason: g.Reason}); err != nil {
			return err
		}
		k.logf("placement: group %s is served by %s (epoch %d): %s", g.Name, g.Owner, g.Epoch, g.Reason)
	}
	if len(errs) > 0 {
		return fmt.Errorf("placement: no answer from %v", errs)
	}
	return nil
}

// View is the placement as recorded, with this host's marker as it is now.
func (k *Keeper) View(ctx context.Context) (*View, error) {
	markers, err := k.DB.GroupMarkers(ctx)
	if err != nil {
		return nil, err
	}
	prev, err := k.DB.Placements(ctx)
	if err != nil {
		return nil, err
	}
	return &View{Host: k.Self, TakenAt: k.now().UTC(), Marker: k.legacyMarker(), Markers: k.ownMarkers(), Groups: Derive(k.Manifest, markers, prev, k.now()),
		Uncovered: uncovered(k.Manifest)}, nil
}

// Run refreshes at once and then every interval until ctx ends. A failed refresh is logged when it starts failing and when it stops.
func (k *Keeper) Run(ctx context.Context, interval time.Duration) {
	failing := ""
	for {
		err := k.Refresh(ctx)
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			k.logf("%v", err)
		case err == nil && failing != "":
			failing = ""
			k.logf("placement: every marker host answers again")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func (k *Keeper) logf(f string, a ...any) {
	if k.Logf != nil {
		k.Logf(f, a...)
	}
}
