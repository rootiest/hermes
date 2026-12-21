// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
)

// Scope is what `hermes update all` covers on one host (hermes #276; docs/rollout/failover.md, "Updating every service"): the services that run here outside
// the failover groups (Local, updated by this host alone), the groups this host is the home of (Groups, updated through the home's update so that
// their standby follows), and the services that have a copy here that is not this host's to update (Elsewhere, with why).
type Scope struct {
	Local     []string
	Groups    map[string][]string
	Elsewhere map[string]string
}

// GroupOf is the group a service of the scope is updated with ("" for a local one, or one that is not updated here).
func (s Scope) GroupOf(service string) string {
	for g, ids := range s.Groups {
		if slices.Contains(ids, service) {
			return g
		}
	}
	return ""
}

// GroupNames are the scope's groups, sorted.
func (s Scope) GroupNames() []string {
	var out []string
	for g := range s.Groups {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// ScopeOf is self's scope. A service runs here when self is its home or one of its live hosts. One in a failover group is the group's: updated here
// when self is the group's home, else on the home (this host's copy follows it, `hermes update services --sync-standby`). A drill group's service
// is never updated. A service of which self holds only a standby copy (a fallback) is the home's.
func ScopeOf(m *manifest.Manifest, self string) Scope {
	sc := Scope{Groups: map[string][]string{}, Elsewhere: map[string]string{}}
	ids := make([]string, 0, len(m.Services))
	for id := range m.Services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := m.Services[id]
		runs := s.Home == self || slices.Contains(s.Live, self)
		standbyHere := slices.Contains(s.Fallbacks, self)
		if !runs && !standbyHere {
			continue
		}
		if g := m.Membership(id).Group; g != "" {
			fg := m.FailoverGroups[g]
			switch {
			case fg.Drill:
				sc.Elsewhere[id] = fmt.Sprintf("drill group %s's: never updated", g)
			case fg.Home == self:
				sc.Groups[g] = append(sc.Groups[g], id)
			default:
				sc.Elsewhere[id] = fmt.Sprintf("group %s's: updated on its home %s, which this host follows (hermes update services --sync-standby %s)", g, fg.Home, g)
			}
			continue
		}
		if !runs {
			sc.Elsewhere[id] = fmt.Sprintf("a standby copy of %s's: updated there", s.Home)
			continue
		}
		sc.Local = append(sc.Local, id)
	}
	return sc
}

// LiveElsewhere is the other hosts a service runs on at the same time as self (its live hosts but self).
func LiveElsewhere(m *manifest.Manifest, self, service string) []string {
	var out []string
	for _, h := range m.Services[service].Live {
		if h != self {
			out = append(out, h)
		}
	}
	return out
}

// LocalUses are the images of the local services, as standby.Checker.Uses lists a group's: every compose service of each one's compose project
// (here every one, even when two run the same image: each is its own update), and the services whose project cannot be read.
func LocalUses(m *manifest.Manifest, self, home string, ids []string, compose func(ctx context.Context, dir string) (standby.Compose, error)) func(ctx context.Context) ([]standby.Use, []standby.Result, error) {
	return func(ctx context.Context) ([]standby.Use, []standby.Result, error) {
		var uses []standby.Use
		var unread []standby.Result
		for _, id := range ids {
			dir := m.Services[id].ComposeDir(self)
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(home, dir)
			}
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				unread = append(unread, standby.Result{Service: id, Check: "compose", Status: standby.Fail, Detail: fmt.Sprintf("the compose directory %s is not on %s", dir, self)})
				continue
			}
			cfg, err := compose(ctx, dir)
			if err != nil {
				unread = append(unread, standby.Result{Service: id, Check: "compose", Status: standby.Fail, Detail: fmt.Sprintf("docker compose cannot read %s: %s", dir, oneLine(err))})
				continue
			}
			names := make([]string, 0, len(cfg.Services))
			for n := range cfg.Services {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				s := cfg.Services[n]
				ref := s.Image
				if ref == "" && s.Build != nil {
					ref = cfg.Project + "-" + n // compose's tag for an image it builds and nobody named
				}
				if ref == "" {
					continue
				}
				label := id
				if n != id {
					label = id + "/" + n
				}
				uses = append(uses, standby.Use{Label: label, Service: id, Compose: n, Dir: dir, Ref: standby.Normalize(ref), Built: s.Build != nil})
			}
		}
		return uses, unread, nil
	}
}
