// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// MoveFor is how long a running promote or failback plan is listed on /maintenance: plans have no deadline of their own, and a plan that is stuck must stop
// counting as planned, so the page lists it for this long from its start.
const MoveFor = 30 * time.Minute

// Planned builds /maintenance, the page that tells the status page what is planned on this host (docs/heartbeat.md): this host's maintenance window, the drills
// it decides, and the promote or failback plans a drill is running. The status page quiets its alerts for what is listed, until the time given. Everything it
// reads is a file or a record that ends on its own, and a source it cannot read is left out: a page that holds less is the safe way to be wrong.
type Planned struct {
	Manifest        *manifest.Manifest
	Self            string
	DataDir         string // where the drill files are
	MaintenanceFile string
	Snapshot        func() *catalog.Snapshot // this host's last scan, for the containers of a group's services; nil: no scope lines
	DB              *state.DB                // the plans; nil: no move lines
	Now             func() time.Time
}

// Lines are the page: one line each, sorted by kind (window, drill, move, scope) and then by group.
//
//	window <until> <reason...>                  this host is in a maintenance window
//	drill <group> <until> <phase>               drill mode is on for the group and this host decides it; phase is the drill file's home: down or up
//	move <group> <promote|failback> <until>     the group is in drill mode and a plan of it is running on this host
//	scope <group> <host> <container>            for each group named above, a container of its services, on its home and on its first backup
//
// Times are epoch seconds. A `move` is listed only while the group's drill is: a promotion the live decider makes for a real failure is not planned and is never
// listed, so the status page does not mute a failover that is really happening.
func (p *Planned) Lines(ctx context.Context) []string {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	var out []string
	if st, err := maintenance.Read(p.MaintenanceFile, now); err == nil && st.Active {
		l := fmt.Sprintf("window %d", st.Until.Unix())
		if r := oneLine(st.Reason); r != "" {
			l += " " + r
		}
		out = append(out, l)
	}
	var drills, moves []string
	var groups []string
	if p.Manifest != nil {
		names := make([]string, 0, len(p.Manifest.FailoverGroups))
		for name := range p.Manifest.FailoverGroups {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if p.Manifest.Decider(name) != p.Self {
				continue
			}
			d, ok, err := failover.ReadDrill(failover.DrillPath(p.DataDir, name))
			if err != nil || !ok || !now.Before(d.Until) {
				continue
			}
			groups = append(groups, name)
			drills = append(drills, fmt.Sprintf("drill %s %d %s", name, d.Until.Unix(), d.Home))
			if p.DB == nil {
				continue
			}
			if plan, err := p.DB.RunningPlan(ctx, name); err == nil && plan != nil && now.Before(plan.Created.Add(MoveFor)) {
				moves = append(moves, fmt.Sprintf("move %s %s %d", name, plan.Kind, plan.Created.Add(MoveFor).Unix()))
			}
		}
	}
	out = append(out, drills...)
	out = append(out, moves...)
	for _, name := range groups {
		out = append(out, p.scope(name)...)
	}
	return out
}

// scope lists the containers of a group's services as this host sees them, for the group's home and its first backup: a service's compose directory is the
// same on both, so its containers are named alike.
func (p *Planned) scope(group string) []string {
	if p.Snapshot == nil {
		return nil
	}
	snap := p.Snapshot()
	g := p.Manifest.FailoverGroups[group]
	if snap == nil || len(g.Backups) == 0 {
		return nil
	}
	member := map[string]bool{}
	for _, id := range p.Manifest.GroupServices(group) {
		member[id] = true
	}
	seen := map[string]bool{}
	var names []string
	for _, svc := range snap.Services {
		if !member[svc.ID] {
			continue
		}
		for _, c := range svc.Containers {
			if !seen[c.Name] && !strings.ContainsAny(c.Name, " \t\n") {
				seen[c.Name] = true
				names = append(names, c.Name)
			}
		}
	}
	sort.Strings(names)
	var out []string
	for _, host := range append([]string{g.Home}, g.Backups...) {
		for _, n := range names {
			out = append(out, fmt.Sprintf("scope %s %s %s", group, host, n))
		}
	}
	return out
}

// oneLine makes free text fit on a line.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
