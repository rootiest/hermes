// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
)

// FailoverGroup is the unit that fails over and back (docs/rollout/failover.md): a home host and its ordered backups. Its services move together, and a person allows
// or rejects the move of the whole group.
type FailoverGroup struct {
	Home    string      `yaml:"home"`
	Backups []string    `yaml:"backups"`
	Notes   string      `yaml:"notes,omitempty"`
	Check   *GroupCheck `yaml:"check,omitempty"` // how the decider tells that the home is down; without it the group is not judged
	// Receive is how the home takes its data back in a failback (docs/rollout/failover.md, M4d, E3c); without it the group cannot fail back through Hermes.
	Receive *GroupReceive `yaml:"receive,omitempty"`
	// Promote and Failback are the backups' part (docs/rollout/failover.md, M4d, E4): what a backup stops while it serves (each its own), and how a failback is
	// checked.
	Promote  *GroupPromote  `yaml:"promote,omitempty"`
	Failback *GroupFailback `yaml:"failback,omitempty"`
	// Drill marks a group that exists only to be drilled (docs/rollout/failover.md, M4d E4e): its services are throwaway, Hermes promotes and fails it back for
	// real but only in drill mode, on simulated checks, and the shadow and the placement leave it alone. It needs its own Marker, so the bash
	// scripts' promoted marker on the first backup is never touched, and may have no check (or a check with no pool: nothing is pinned).
	Drill bool `yaml:"drill,omitempty"`
	// Fence is what the group's home does when the backup holds the group and its own copies run (docs/rollout/failover.md, "The fence"): "dry-run" (the default)
	// says what it would stop, "on" stops them, "off" does nothing. A drill group has no fence.
	Fence string `yaml:"fence,omitempty"`
	// SelfFence is what the group's home does when it sees neither the internet nor its decider (docs/rollout/failover.md, "The self-fence"): "on" stops its
	// copies one minute before the earliest possible promotion and starts them again once it can tell the group has not moved, "dry-run" (the
	// default) says what it would do, "off" does nothing. A drill group has none.
	SelfFence string `yaml:"self_fence,omitempty"`
	// Decider is the host that judges this group first, when it is not the one the rule gives (the witness, unless the witness is the group's home:
	// then the first backup). A live decider must be one of the backups, where the plans run (asking another host to run them is not built), so a
	// group none of whose backups is the witness names one here (group C of the Gitea pilot, docs/rollout/gitea-move.md). The group's other backups decide after
	// it, in order (Deciders, docs/rollout/second-backup.md).
	Decider string `yaml:"decider,omitempty"`
	// Marker is the group's own promoted marker, the same path on every backup (a path like a host's promoted_marker); without it the group uses its
	// first backup's promoted_marker, which can then speak for that one group only. A group with a second backup needs one (docs/rollout/second-backup.md).
	Marker string `yaml:"marker,omitempty"`
}

// GroupMarker is the file on a backup whose existence means the group is promoted there: the group's own marker (the same path on every backup), or
// the first backup's promoted_marker.
func (m *Manifest) GroupMarker(group string) string {
	g, ok := m.FailoverGroups[group]
	if !ok || len(g.Backups) == 0 {
		return ""
	}
	if g.Marker != "" {
		return g.Marker
	}
	return m.Hosts[g.Backups[0]].PromotedMarker
}

// GroupPromote is what a backup does besides starting its copies.
type GroupPromote struct {
	// Stop are the backups' own services stopped while one serves the group, and started again by the failback (Heracles's CI runner: it must
	// not compete with the promoted services for memory, or take jobs from the promoted Gitea). Each backup stops only those whose home it is.
	Stop []string `yaml:"stop,omitempty"`
}

// GroupFailback is what a failback needs that the data entries do not say.
type GroupFailback struct {
	// Readable are services whose standby copies a root process writes 0600 (Portainer's): they are handed to Hermes's user before they are
	// lent, as failback-fwd.sh does.
	Readable []string `yaml:"readable,omitempty"`
	// Verify are the URLs that must answer at the home's public address before the failback passes its point of no return.
	Verify []Verify `yaml:"verify"`
}

// Verify is one URL a failback checks; Status 0 accepts any answer below 500 (a redirect to a login page is alive), else exactly that status.
type Verify struct {
	URL    string `yaml:"url"`
	Status int    `yaml:"status,omitempty"`
}

// GroupReceive is the home's part of a failback that the data entries do not say.
type GroupReceive struct {
	PauseJobs []string `yaml:"pause_jobs,omitempty"` // the home's cron jobs that read the data, paused while it is replaced (Atlas's standby-snapshot)
	// StartFirst are services started before the rest, each waited for until a container is healthy (Pocket ID, which the others sign in with).
	StartFirst []StartFirst `yaml:"start_first,omitempty"`
	// Containers names, per service, the compose services that stop and start with the data (Heracles's hub: hub-support only); default the
	// whole compose directory.
	Containers map[string][]string `yaml:"containers,omitempty"`
	// NoArchive are services whose trees are not archived before they are replaced, only their databases: a tree too big to archive every time
	// (Gitea's 6.5 GB), whose set-aside copy is backup enough because the service writes new files rather than changing old ones (git's objects).
	NoArchive []string `yaml:"no_archive,omitempty"`
}

// StartFirst is a service started first, and the container whose health check must say healthy before the rest start.
type StartFirst struct {
	Service string `yaml:"service"`
	Healthy string `yaml:"healthy"`
}

// GroupCheck is what the decider probes (the three checks of docs/rollout/failover.md): URL over HTTPS at the home's public address (any HTTP answer, a 5xx too,
// means alive), the home's tailnet address with tailscale ping, and the home's Cloudflare load balancer Pool.
type GroupCheck struct {
	URL  string `yaml:"url"`
	Pool string `yaml:"pool"` // the pool's id
}

// Cloudflare is the account of the load balancer, and where each decider keeps its token (read-only for the checks).
type Cloudflare struct {
	Account string `yaml:"account"`
	Token   string `yaml:"token,omitempty"` // a file, relative to the home directory; default .config/hermes/cloudflare-token
}

// DefaultCloudflareToken is where a host keeps its Cloudflare token unless the manifest says otherwise.
const DefaultCloudflareToken = ".config/hermes/cloudflare-token"

// NoFailover is Service.Failover for a service deliberately left where it is: never adopted into a group, and no notice about it.
const NoFailover = "none"

// NoStandbyCopy is Service.StandbyCopy for a service whose data is deliberately not copied to its group's backups: a promotion starts it on what is there.
const NoStandbyCopy = "none"

// CopyMissing says why Hermes installs no copy of a service's data on that backup of its group, where a promotion would start it on whatever is there; ""
// when it installs one, the service keeps no data, or its standby_copy says none is meant.
func (m *Manifest) CopyMissing(id, backup string) string {
	s := m.Services[id]
	if s.StandbyCopy == NoStandbyCopy || !slices.ContainsFunc(s.Data, func(d Data) bool { return d.Kind != KindNone }) {
		return ""
	}
	_, to := s.ReplicaHosts()
	switch {
	case s.Replica == nil:
		return "it has no replica block"
	case !s.Replica.Install: // needs mode: on
		return "its replica installs nothing (install is not set)"
	case !slices.Contains(to, backup):
		return "its replica.to does not name " + backup
	}
	return ""
}

// Membership is how a service belongs to a failover group.
type Membership struct {
	Group string // "" when it is in none
	// Adopted is true when the service names no group and the adoption rule put it in this one (docs/rollout/failover.md, decision 1).
	Adopted bool
	// Uncovered is set (with Group "") when the service names no group, would be adopted by Candidate, but has no copy on its first backup: it is not
	// promoted.
	Uncovered bool
	Candidate string
}

// Decider is the host that judges a group: the group's own `decider:` when it names one; else the witness, unless the witness is the group's home
// (it cannot judge its own outage), then the group's first backup.
func (m *Manifest) Decider(group string) string {
	g, ok := m.FailoverGroups[group]
	if !ok || len(g.Backups) == 0 {
		return ""
	}
	if g.Decider != "" {
		return g.Decider
	}
	for _, name := range sortedKeys(m.Hosts) {
		if m.Hosts[name].Role == RoleWitness && name != g.Home {
			return name
		}
	}
	return g.Backups[0]
}

// Deciders are the hosts that judge a group, in order (docs/rollout/second-backup.md): its Decider, then the group's other backups as listed. A decider after the
// first judges a promotion only while every one before it cannot act.
func (m *Manifest) Deciders(group string) []string {
	d := m.Decider(group)
	if d == "" {
		return nil
	}
	out := []string{d}
	for _, b := range m.FailoverGroups[group].Backups {
		if !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	return out
}

// Membership says which failover group a service is in. A service that names one is in it; one that names none is adopted by the group with the most
// members whose home is the service's home (a tie goes to the group whose name sorts first), if its fallbacks include that group's first backup, where
// a copy of it is kept; otherwise it is uncovered. Services on a standalone host, live services and those marked none are never adopted.
func (m *Manifest) Membership(id string) Membership {
	s, ok := m.Services[id]
	if !ok || s.Failover == NoFailover {
		return Membership{}
	}
	if s.Failover != "" {
		return Membership{Group: s.Failover}
	}
	// a live service has no home, and no group's home is a standalone host, so neither is ever adopted
	if s.Home == "" {
		return Membership{}
	}
	members := map[string]int{}
	for _, sid := range sortedKeys(m.Services) {
		if g := m.Services[sid].Failover; g != "" { // no group is named none
			members[g]++
		}
	}
	best := ""
	for _, name := range sortedKeys(m.FailoverGroups) {
		if m.FailoverGroups[name].Home != s.Home {
			continue
		}
		if best == "" || members[name] > members[best] {
			best = name
		}
	}
	if best == "" {
		return Membership{}
	}
	if g := m.FailoverGroups[best]; len(g.Backups) == 0 || !slices.Contains(s.Fallbacks, g.Backups[0]) {
		return Membership{Uncovered: true, Candidate: best}
	}
	return Membership{Group: best, Adopted: true}
}

// GroupServices are the services that move with a group, explicit members and adopted ones, by id.
func (m *Manifest) GroupServices(group string) []string {
	var ids []string
	for _, id := range sortedKeys(m.Services) {
		if m.Membership(id).Group == group {
			ids = append(ids, id)
		}
	}
	return ids
}

// failoverNotes are the Lint notes of the adoption rule: a service that was adopted or is uncovered, so that it gets a group (or none).
func (m *Manifest) failoverNotes() []string {
	var notes []string
	for _, id := range sortedKeys(m.Services) {
		mb := m.Membership(id)
		switch {
		case mb.Adopted:
			notes = append(notes, fmt.Sprintf("services.%s.failover: not set, so it fails over with group %s (the most services on %s); set failover: %s, or %s",
				id, mb.Group, m.Services[id].Home, mb.Group, NoFailover))
		case mb.Uncovered:
			notes = append(notes, fmt.Sprintf("services.%s.failover: not set, and it has no copy on %s, so it would not come back if %s failed over; set failover: %s to leave it out",
				id, m.FailoverGroups[mb.Candidate].Backups[0], m.Services[id].Home, NoFailover))
		}
	}
	for _, name := range sortedKeys(m.FailoverGroups) {
		g := m.FailoverGroups[name]
		if d := m.Decider(name); g.Check != nil && !g.Drill && g.Decider == "" && len(g.Backups) > 0 && d != g.Backups[0] {
			notes = append(notes, fmt.Sprintf("failover_groups.%s.decider: not set, so %s (the witness) judges the group first and promotes its own copy, before the first backup %s; set decider: to the one that is meant",
				name, d, g.Backups[0]))
		}
		for _, id := range m.GroupServices(name) {
			for _, b := range g.Backups {
				if why := m.CopyMissing(id, b); why != "" {
					notes = append(notes, fmt.Sprintf("services.%s.replica: group %s would start it on %s without a copy of its data: %s; set standby_copy: %s if that is meant",
						id, name, b, why, NoStandbyCopy))
				}
			}
			if from, _ := m.Services[id].ReplicaHosts(); from != "" && from != g.Home {
				notes = append(notes, fmt.Sprintf("services.%s.replica.from: %s is not the home of group %s, %s: the backups' copies are of another host's data", id, from, name, g.Home))
			}
		}
	}
	return notes
}

var hex32RE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// validateFailover checks the groups and each service's membership.
func (m *Manifest) validateFailover(add func(string, string, ...any)) {
	if c := m.Cloudflare; c != nil {
		if !hex32RE.MatchString(c.Account) {
			add("cloudflare.account", "must be a Cloudflare account id (32 hex digits), got %q", c.Account)
		}
		if c.Token != "" {
			if err := checkDirPath(c.Token); err != nil {
				add("cloudflare.token", "%v", err)
			}
		}
	}
	firstOf := map[string]string{}   // first backup -> the group it is first for
	ownMarker := map[string]string{} // backup and marker -> the group that uses it
	for _, name := range sortedKeys(m.FailoverGroups) {
		g := m.FailoverGroups[name]
		where := "failover_groups." + name
		if len(g.Backups) > 0 && g.Marker == "" {
			// a host has one promoted marker, so it can say which group is promoted only if it is the first backup of one (a group with a marker of
			// its own does not use it)
			if other, ok := firstOf[g.Backups[0]]; ok {
				add(where+".backups", "%q is already the first backup of group %s: its one promoted_marker could not say which group is promoted", g.Backups[0], other)
			}
			firstOf[g.Backups[0]] = name
		}
		if !nameRE.MatchString(name) || name == NoFailover {
			add(where, "name must match %s and not be %q", nameRE, NoFailover)
		}
		h, ok := m.Hosts[g.Home]
		switch {
		case !ok:
			add(where+".home", "unknown host %q", g.Home)
		case h.Role == RoleStandalone:
			add(where+".home", "%q is standalone and never fails over", g.Home)
		}
		if len(g.Backups) == 0 {
			add(where+".backups", "at least one backup is required")
		}
		seen := map[string]bool{}
		for _, b := range g.Backups {
			bh, ok := m.Hosts[b]
			switch {
			case !ok:
				add(where+".backups", "unknown host %q", b)
			case b == g.Home:
				add(where+".backups", "%q is the home host", b)
			case seen[b]:
				add(where+".backups", "%q is listed twice", b)
			case bh.Role == RoleStandalone:
				add(where+".backups", "%q is standalone and cannot take over services", b)
			}
			seen[b] = true
		}
		if c := g.Check; c != nil {
			if u, err := url.Parse(c.URL); err != nil || u.Scheme != "https" || u.Host == "" || u.Port() != "" {
				add(where+".check.url", "must be an https:// URL on the default port, got %q", c.URL)
			}
			// a group whose DNS target routes it (docs/flip.md, step 4) needs no pool, nor does a drill group
			if !hex32RE.MatchString(c.Pool) && !(c.Pool == "" && (g.Drill || m.DNS.GroupTarget(name) != "")) {
				add(where+".check.pool", "must be a Cloudflare pool id (32 hex digits), got %q (or leave it out when a dns target follows the group)", c.Pool)
			}
			if m.Hosts[g.Home].Public == "" {
				add(where+".check", "the home %q has no public address to probe", g.Home)
			}
			if m.Cloudflare == nil && c.Pool != "" {
				add(where+".check", "needs the top-level cloudflare block (the account of the pool)")
			}
		}
		if r := g.Receive; r != nil {
			for _, j := range r.PauseJobs {
				if _, ok := m.Hosts[g.Home].Jobs[j]; !ok {
					add(where+".receive.pause_jobs", "%q is not a job of the home %s", j, g.Home)
				}
			}
			seenFirst := map[string]bool{}
			for _, f := range r.StartFirst {
				switch {
				case m.Membership(f.Service).Group != name:
					add(where+".receive.start_first", "%q is not a service of group %s", f.Service, name)
				case seenFirst[f.Service]:
					add(where+".receive.start_first", "%q is listed twice", f.Service)
				case !nameRE.MatchString(f.Healthy):
					add(where+".receive.start_first", "%s: healthy must name a container, got %q", f.Service, f.Healthy)
				}
				seenFirst[f.Service] = true
			}
			for _, id := range r.NoArchive {
				if m.Membership(id).Group != name {
					add(where+".receive.no_archive", "%q is not a service of group %s", id, name)
				}
			}
			for _, id := range sortedKeys(r.Containers) {
				if m.Membership(id).Group != name {
					add(where+".receive.containers", "%q is not a service of group %s", id, name)
				}
				if len(r.Containers[id]) == 0 {
					add(where+".receive.containers", "%s: name at least one compose service, or leave it out for the whole directory", id)
				}
				for _, c := range r.Containers[id] {
					if !nameRE.MatchString(c) {
						add(where+".receive.containers", "%s: %q is not a compose service name", id, c)
					}
				}
			}
		}
		if p := g.Promote; p != nil {
			for _, id := range p.Stop {
				svc, ok := m.Services[id]
				switch {
				case !ok:
					add(where+".promote.stop", "unknown service %q", id)
				case !slices.Contains(g.Backups, svc.Home):
					add(where+".promote.stop", "%q does not run on a backup of the group (%v)", id, g.Backups)
				}
			}
		}
		if f := g.Failback; f != nil {
			for _, id := range f.Readable {
				if m.Membership(id).Group != name {
					add(where+".failback.readable", "%q is not a service of group %s", id, name)
				}
			}
			if len(f.Verify) == 0 {
				add(where+".failback.verify", "at least one URL must be checked before the failback passes its point of no return")
			}
			for _, v := range f.Verify {
				if u, err := url.Parse(v.URL); err != nil || u.Scheme != "https" || u.Host == "" || u.Port() != "" {
					add(where+".failback.verify", "must be an https:// URL on the default port, got %q", v.URL)
				}
				if v.Status != 0 && (v.Status < 100 || v.Status > 499) {
					add(where+".failback.verify", "%s: status must be an HTTP status below 500, got %d", v.URL, v.Status)
				}
			}
			if g.Check == nil && !g.Drill {
				add(where+".failback", "needs the group's check (the pool to unpin and the home's public address)")
			}
			if m.Hosts[g.Home].Public == "" {
				add(where+".failback", "the home %q has no public address to check the URLs at", g.Home)
			}
		}
		if g.Marker != "" {
			if err := checkDirPath(g.Marker); err != nil {
				add(where+".marker", "%v", err)
			}
			for _, h := range sortedKeys(m.Hosts) {
				if pm := m.Hosts[h].PromotedMarker; pm != "" && filepath.Clean(pm) == filepath.Clean(g.Marker) {
					add(where+".marker", "is %s's promoted_marker, which the bash scripts read: a group's own marker must be another file", h)
				}
			}
		}
		if g.Marker != "" {
			for _, b := range g.Backups {
				k := b + " " + filepath.Clean(g.Marker)
				if other, ok := ownMarker[k]; ok {
					add(where+".marker", "is group %s's marker too on %s: each group needs its own", other, b)
				}
				ownMarker[k] = name
			}
		}
		if len(g.Backups) > 1 && g.Marker == "" {
			// the marker is how a backup says it holds the group, and a host's promoted_marker speaks for the one group it is the first backup of
			add(where+".marker", "a group with a second backup needs a marker of its own (the same path on every backup): a host's promoted_marker speaks for one group only")
		}
		if d := m.Decider(name); g.Decider == "" && g.Check != nil && !g.Drill && d != "" && !slices.Contains(g.Backups, d) {
			add(where+".decider", "is required: %s, the witness, would judge the group but is not one of its backups %v, where its plans run, so nothing would ever promote it", d, g.Backups)
		}
		if g.Decider != "" {
			switch dh, ok := m.Hosts[g.Decider]; {
			case !ok:
				add(where+".decider", "unknown host %q", g.Decider)
			case dh.Role == RoleStandalone:
				add(where+".decider", "%s is standalone and cannot judge a group", g.Decider)
			case g.Decider == g.Home:
				add(where+".decider", "%s is the group's home: the decider must see it from outside", g.Decider)
			case !slices.Contains(g.Backups, g.Decider):
				add(where+".decider", "must be one of the group's backups %v, where its plans run: a decider elsewhere could never act", g.Backups)
			}
		}
		switch g.Fence {
		case "", "off", "dry-run", "on":
		default:
			add(where+".fence", "must be off, dry-run or on, got %q", g.Fence)
		}
		if g.Drill && g.Fence != "" {
			add(where+".fence", "a drill group has no fence")
		}
		switch g.SelfFence {
		case "", "off", "dry-run", "on":
		default:
			add(where+".self_fence", "must be off, dry-run or on, got %q", g.SelfFence)
		}
		if g.Drill && g.SelfFence != "" {
			add(where+".self_fence", "a drill group has no self-fence")
		}
		if g.Drill && g.Marker == "" {
			add(where+".marker", "a drill group needs a marker of its own, so a drill never touches the promoted marker the bash scripts read")
		}
		if len(g.Backups) > 0 && m.GroupMarker(name) == "" {
			add(where+".backups", "the first backup %q needs a promoted_marker (or the group a marker): it is how the group is known to be promoted", g.Backups[0])
		}
	}
	for _, id := range sortedKeys(m.Services) {
		s := m.Services[id]
		if s.Failover == "" || s.Failover == NoFailover {
			continue
		}
		where := "services." + id + ".failover"
		g, ok := m.FailoverGroups[s.Failover]
		if !ok {
			add(where, "unknown failover group %q", s.Failover)
			continue
		}
		hosts := append([]string{g.Home}, g.Backups...)
		switch {
		case s.Home != "":
			// a home service: the group's home, and its fallbacks start with the group's backups in the same order (they say where its copy is
			// kept). More after them are copies the group never promotes to: a planned move's target (docs/rollout/gitea-move.md, P1)
			if s.Home != g.Home {
				add(where, "group %s's home is %s, the service's is %s", s.Failover, g.Home, s.Home)
			} else if len(s.Fallbacks) < len(g.Backups) || !slices.Equal(s.Fallbacks[:len(g.Backups)], g.Backups) {
				add(where, "the service's fallbacks %v must start with group %s's backups %v", s.Fallbacks, s.Failover, g.Backups)
			}
		default:
			// a live service (the hub): it runs on every host of the group, and what moves is its standby containers on the backups
			for _, h := range hosts {
				if !slices.Contains(s.Live, h) {
					add(where, "a live service in group %s must run on %s", s.Failover, h)
				}
			}
			for _, b := range g.Backups {
				if len(s.StandbyContainers[b]) == 0 {
					add(where, "a live service in group %s needs standby_containers on %s: they are what a promotion starts", s.Failover, b)
				}
			}
		}
	}
}
