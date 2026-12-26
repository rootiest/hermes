// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package placement says which host serves each failover group (docs/rollout/failover.md, M4a). Placement is derived: a group is served by its home, unless one
// of its backups has the group's promoted marker (the file a promotion writes); of two that have it, the one whose promotion is newer (docs/rollout/second-backup.md,
// D3). Every host asks each group's backups about their markers and keeps the last answers, so a host that stops answering is remembered as it was
// (fail static).
package placement

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// StaleAfter is how old a host's last answer may be before the groups it decides are marked stale.
const StaleAfter = 5 * time.Minute

// Service is a member of a group.
type Service struct {
	ID      string `json:"id"`
	Adopted bool   `json:"adopted,omitempty"` // it names no group; the adoption rule put it here (docs/rollout/failover.md, decision 1)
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
	// Heard is when the owner last said it has the marker (a backup owner), or the first backup that it has not (at home: the latest word, when the
	// first backup has never been heard); Stale is set when that is longer ago than StaleAfter (or never).
	Heard    time.Time `json:"heard"`
	Stale    bool      `json:"stale,omitempty"`
	Services []Service `json:"services"`
	// Words are each backup's last word about the marker, in the group's order (absent: never heard).
	Words []Word `json:"words,omitempty"`
}

// Word is what one backup last said about the group's marker.
type Word struct {
	Host    string    `json:"host"`
	Present bool      `json:"present"`
	Since   time.Time `json:"since,omitzero"` // when its promotion began, as its marker says
	Heard   time.Time `json:"heard"`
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

// GroupMarker is the promoted marker of one group this host is a backup of (a host that backs up two groups has two).
type GroupMarker struct {
	Group   string    `json:"group"`
	Path    string    `json:"path"`
	Present bool      `json:"present"`
	Since   time.Time `json:"since,omitzero"` // when the promotion began, as the marker says (zero: it does not)
	// Superseded names the backup whose newer promotion superseded this one (docs/rollout/second-backup.md, D3): the file is there, but it is no owner's, and it is
	// answered as not present.
	Superseded string `json:"superseded,omitempty"`
	// Copies says, with Present, whether any of the group's copies runs on this host now: CopiesRun, CopiesStopped or CopiesUnknown (Docker did not
	// say). "" from a build before it, which does not say.
	Copies string `json:"copies,omitempty"`
}

// What GroupMarker.Copies says.
const (
	CopiesRun     = "running"
	CopiesStopped = "stopped"
	CopiesUnknown = "unknown"
)

// View is what GET /v1/placement answers and `hermes placement` prints.
type View struct {
	Host      string        `json:"host"`
	TakenAt   time.Time     `json:"taken_at"`
	Marker    *Marker       `json:"marker,omitempty"`  // this host's marker, when it has one (of the first group it is a first backup of: what a build that knew one per host asks for)
	Markers   []GroupMarker `json:"markers,omitempty"` // the marker of every group it is a backup of, by group
	Groups    []Group       `json:"groups"`
	Uncovered []Uncovered   `json:"uncovered"`
	// Internet is whether this host sees the internet itself, looked at as it is asked, and only when it is (`?internet=1`): a home's self-fence asks
	// the deciders of a group with two backups (docs/rollout/failover.md, "The self-fence").
	Internet *bool `json:"internet,omitempty"`
	// Decides are the groups this host really decides now: taken over here, with their live decider running. null when it cannot tell; a build from
	// before it does not say.
	Decides []string `json:"decides"`
}

// WordOf is what host, one of the group's backups, last said about the group's marker, among the words this host keeps.
func WordOf(m *manifest.Manifest, words map[string]state.GroupMarker, group, host string) (state.GroupMarker, bool) {
	bs := m.FailoverGroups[group].Backups
	return state.BackupWord(words, group, host, len(bs) > 0 && bs[0] == host)
}

// Derive works out every group's placement from the backups' last words about the markers and the placements recorded before, which give the
// epoch: it stays while the owner does and grows by one when the owner changes. The owner is the backup whose marker is present; of two, the one
// whose promotion is newer, a marker with no time being the oldest and a tie going to the earlier backup; none present among those heard, the home.
// A backup never heard from is left out, and a group none of whose backups has been heard from keeps its recorded owner.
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
		marker := m.GroupMarker(name)
		var owner *state.GroupMarker
		var heard []string
		var latest time.Time
		for _, b := range fg.Backups {
			mk, ok := WordOf(m, markers, name, b)
			if !ok {
				continue
			}
			g.Words = append(g.Words, Word{Host: b, Present: mk.Present, Since: mk.Since, Heard: mk.Seen})
			heard = append(heard, b)
			if mk.Seen.After(latest) {
				latest = mk.Seen
			}
			if mk.Present && (owner == nil || mk.Since.After(owner.Since)) {
				mk.Host = b
				owner = &mk
			}
		}
		switch {
		case owner != nil:
			g.Owner, g.Heard, g.Reason = owner.Host, owner.Seen, fmt.Sprintf("promoted: %s has %s", owner.Host, marker)
			if others := len(present(g.Words)); others > 1 {
				g.Reason += fmt.Sprintf(" (the newest of %d backups that have it)", others)
			}
		case len(heard) == 0:
			g.Reason = fmt.Sprintf("%s %s not been heard from", strings.Join(fg.Backups, " and "), has(len(fg.Backups)))
		default:
			g.Owner, g.Reason = fg.Home, fmt.Sprintf("at home: %s %s no %s", strings.Join(heard, " and "), has(len(heard)), marker)
			g.Heard = latest
			if w, _ := WordOf(m, markers, name, fg.Backups[0]); heard[0] == fg.Backups[0] {
				g.Heard = w.Seen
			}
		}
		g.Stale = now.Sub(g.Heard) > StaleAfter // zero when never heard, and so stale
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

func has(n int) string {
	if n > 1 {
		return "have"
	}
	return "has"
}

func present(ws []Word) []Word {
	var out []Word
	for _, w := range ws {
		if w.Present {
			out = append(out, w)
		}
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
	// Peer asks another host whether it has the promoted marker of a group it is a backup of, and since when its promotion began.
	Peer func(ctx context.Context, host, group string) (present bool, since time.Time, err error)
	// Copies says whether any of a group's copies runs on this host now; asked only while the group's marker is here. nil: the view does not say.
	Copies func(ctx context.Context, group string) (bool, error)
	// Decides are the groups this host decides now (View.Decides); nil: the view does not say.
	Decides func(ctx context.Context) ([]string, error)
	Now     func() time.Time
	Logf    func(string, ...any)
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
// The legacy marker counts only those this host is the first backup of; the others are asked of every backup.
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

// groupMarker is a group's promoted marker on this host, read now; nil when the manifest gives it none.
func (k *Keeper) groupMarker(group string) *GroupMarker {
	p := k.Manifest.GroupMarker(group)
	if p == "" {
		return nil
	}
	full := p
	if !filepath.IsAbs(full) {
		full = filepath.Join(k.Home, full)
	}
	b, err := os.ReadFile(full)
	if err != nil {
		_, serr := os.Stat(full) // a marker that cannot be read is there all the same
		return &GroupMarker{Group: group, Path: p, Present: serr == nil}
	}
	if by := executor.MarkerSuperseded(b); by != "" {
		return &GroupMarker{Group: group, Path: p, Superseded: by}
	}
	return &GroupMarker{Group: group, Path: p, Present: true, Since: executor.MarkerTime(b)}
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

// ownMarkers are the markers of the groups this host is a backup of, read now.
func (k *Keeper) ownMarkers() []GroupMarker {
	var out []GroupMarker
	for _, n := range k.groups() {
		if slices.Contains(k.Manifest.FailoverGroups[n].Backups, k.Self) {
			if m := k.groupMarker(n); m != nil {
				out = append(out, *m)
			}
		}
	}
	return out
}

// Refresh asks each group's backups about the group's marker (this host by reading the file), records what they said, and records every
// placement that changed. A host that does not answer is left as it was last heard; its error is returned with the others, after everything that
// could be recorded has been.
func (k *Keeper) Refresh(ctx context.Context) error {
	var errs []error
	for _, name := range k.groups() {
		bs := k.Manifest.FailoverGroups[name].Backups
		// before anyone is asked: with a manifest that changed the group's backups, another host's old word would be read as one of theirs
		if err := k.DB.ForgetWords(ctx, name, bs); err != nil {
			return err
		}
		for i, h := range bs {
			var present bool
			var since time.Time
			if h == k.Self {
				if m := k.groupMarker(name); m != nil { // no marker configured: nothing can be promoted here
					present, since = m.Present, m.Since
				}
			} else {
				var err error
				if present, since, err = k.Peer(ctx, h, name); err != nil {
					errs = append(errs, fmt.Errorf("%s (group %s): %w", h, name, err))
					continue
				}
			}
			if err := k.DB.SetBackupWord(ctx, state.GroupMarker{Group: name, Host: h, Present: present, Since: since, Seen: k.now()}, i == 0); err != nil {
				return err
			}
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

// copiesWait is how long Docker has to say what runs: well under the 5 seconds a peer waits for the whole answer.
const copiesWait = 2 * time.Second

func (k *Keeper) copies(ctx context.Context, group string) string {
	ctx, cancel := context.WithTimeout(ctx, copiesWait)
	defer cancel()
	run, err := k.Copies(ctx, group)
	switch {
	case err != nil:
		return CopiesUnknown
	case run:
		return CopiesRun
	}
	return CopiesStopped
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
	own := k.ownMarkers()
	for i := range own {
		if own[i].Present && k.Copies != nil {
			own[i].Copies = k.copies(ctx, own[i].Group)
		}
	}
	var decides []string
	if k.Decides != nil {
		if decides, err = k.Decides(ctx); err != nil {
			decides = nil // not known is not "none": the next decider then takes this one to decide
		} else if decides == nil {
			decides = []string{}
		}
	}
	return &View{Decides: decides, Host: k.Self, TakenAt: k.now().UTC(), Marker: k.legacyMarker(), Markers: own, Groups: Derive(k.Manifest, markers, prev, k.now()),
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
