// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// A live pair (hermes #310; docs/rollout/failover.md, "Updating a live pair") is a service outside the failover groups that runs on several hosts at once on
// shared data: one copy alone is PAIRED and not updated. Its pair update plans every copy, pulls the new images everywhere and compares their
// digests before anything stops, archives the data on every host, and then updates the copies one after the other in one maintenance window:
// the replica's receivers (replica.to) first, its source (replica.from) last. A failure rolls back every copy already updated, with its data,
// in the reverse order.

// The roles of a pair's copies.
const (
	PairReceiver = "receiver" // a host in replica.to: it is fed the source's data
	PairSource   = "source"   // replica.from: it holds the live data
)

// PairCopy is one copy of a pair: its host, its role and its plan there (the planner's, with the pair check left out). Err says why the host
// could not be asked.
type PairCopy struct {
	Host string   `json:"host"`
	Role string   `json:"role"`
	Plan HomePlan `json:"plan"`
	Err  string   `json:"error,omitempty"`
}

// PairPlan is the plan of a pair: its copies in the order they are updated, what the pair as a whole does (Action, Detail: UPDATE, CURRENT, or
// why it is held), and one line per image across the copies (Items, each with the hosts that run it in Pair), as a host's plan shows the pair.
type PairPlan struct {
	Service string     `json:"service"`
	Lead    string     `json:"lead"`
	Order   []string   `json:"order"`
	Copies  []PairCopy `json:"copies,omitempty"`
	Action  string     `json:"action"`
	Detail  string     `json:"detail"`
	Items   []HomeItem `json:"items,omitempty"`
}

// Updates are the items of the copy on host that the pair update changes (none when it changes nothing there).
func (p PairPlan) Updates(host string) []HomeItem {
	var out []HomeItem
	for _, c := range p.Copies {
		if c.Host != host {
			continue
		}
		for _, it := range c.Plan.Items {
			if it.Action == HomeUpdate {
				out = append(out, it)
			}
		}
	}
	return out
}

// PairOrder is the order a pair's copies are updated in and its lead, the host that updates it on a schedule and reports it (the replica's
// source: the one host every copy's data comes from). why says why its copies cannot be updated together ("" when they can): only a pair whose
// data flows one way, from the replica's source to its receivers, has a safe order. A receiver may get one more install from a source that
// still runs the old version, which its new version migrates forward; a source updated first could feed a newer schema to a receiver that
// cannot read it. A pair that shares its data both ways (CouchDB's LiveSync, replicating between its copies on its own) has no such order, and
// Hermes cannot stop that replication for the time of the update: it is refused, to be updated by hand.
func PairOrder(m *manifest.Manifest, service string) (order []string, lead, why string) {
	s := m.Services[service]
	if len(s.Live) < 2 {
		return nil, "", "it runs on one host: it is not a pair"
	}
	lead = s.Live[0]
	if s.Replica == nil {
		return nil, lead, fmt.Sprintf("its copies on %s share data without a replica that says which way it flows (a database in its compose project, "+
			"replicating both ways): no order keeps one copy from feeding a newer schema to an older one, and Hermes cannot stop that replication "+
			"while it updates; update every copy by hand, together", strings.Join(s.Live, " and "))
	}
	from, to := s.ReplicaHosts()
	lead = from
	for _, h := range s.Live {
		if h != from && !slices.Contains(to, h) {
			return nil, lead, fmt.Sprintf("its copy on %s is neither the replica's source (%s) nor one of its receivers (%s): there is no order for it; "+
				"update every copy by hand, together", h, from, strings.Join(to, ", "))
		}
	}
	for _, h := range to {
		if slices.Contains(s.Live, h) {
			order = append(order, h)
		}
	}
	if !slices.Contains(s.Live, from) {
		return nil, lead, fmt.Sprintf("the replica's source %s does not run it live: there is no order for its copies; update every copy by hand, together", from)
	}
	return append(order, from), lead, ""
}

// Role is the role of a host in a pair whose source is lead.
func Role(host, lead string) string {
	if host == lead {
		return PairSource
	}
	return PairReceiver
}

// JudgePair sets what the pair as a whole does from its copies' plans, and its items. Every copy must have been asked and have planned the
// service. Each image that more than one copy runs must be UPDATE or CURRENT on every one of them, and all of them must end on the same image
// (the registry digest each would pull, or runs): copies that would not are held, PAIRED with why, since they would run two versions on one data
// set. A copy that is behind the others (it was updated by hand, or a pair update stopped between its copies) agrees with them when its update
// takes it to the image they run: the pair update then updates it alone, in the pair's order. An image only one copy runs (MollySocket beside
// ntfy on Atlas) is updated with its copy, or left as its own plan says.
func JudgePair(p *PairPlan) {
	p.Items = nil
	for _, c := range p.Copies {
		switch {
		case c.Err != "":
			p.Action, p.Detail = HomeUnknown, fmt.Sprintf("%s could not be asked (%s): every copy must be reachable to update them together", c.Host, c.Err)
		case len(c.Plan.Items) == 0 && len(c.Plan.Unread) > 0:
			p.Action, p.Detail = HomeUnknown, fmt.Sprintf("%s could not read it: %s", c.Host, strings.Join(c.Plan.Unread, "; "))
		case len(c.Plan.Items) == 0:
			p.Action, p.Detail = HomeUnknown, fmt.Sprintf("%s has no image of it to update", c.Host)
		default:
			continue
		}
		p.items(p.Action, p.Detail)
		return
	}
	type use struct {
		host string
		it   HomeItem
	}
	byRepo := map[string][]use{}
	var repos []string
	for _, c := range p.Copies {
		for _, it := range c.Plan.Items {
			r := imageref.Repo(it.Ref)
			if _, ok := byRepo[r]; !ok {
				repos = append(repos, r)
			}
			byRepo[r] = append(byRepo[r], use{c.Host, it})
		}
	}
	changes := false
	for _, r := range repos {
		uses := byRepo[r]
		hosts := map[string]bool{}
		for _, u := range uses {
			hosts[u.host] = true
			changes = changes || u.it.Action == HomeUpdate
		}
		if len(hosts) < 2 {
			continue // one copy's own image
		}
		for _, u := range uses {
			if u.it.Action != HomeUpdate && u.it.Action != HomeCurrent {
				p.Action, p.Detail = u.it.Action, fmt.Sprintf("held with its pair: on %s, %s is %s: %s", u.host, itemName(u.it), strings.ToUpper(u.it.Action), u.it.Detail)
				p.items(p.Action, p.Detail)
				return
			}
		}
		want := imageref.Digest(uses[0].it.From)
		for _, u := range uses {
			if d := imageref.Digest(u.it.From); d == "" || d != want {
				var ends []string
				for _, u := range uses {
					ends = append(ends, fmt.Sprintf("%s %s %s", u.host, map[bool]string{true: "would take", false: "runs"}[u.it.Action == HomeUpdate], orDash(shortDigest(u.it.From))))
				}
				p.Action, p.Detail = HomePaired, fmt.Sprintf("its copies would not end on one image of %s (%s): update every copy by hand, together", r, strings.Join(ends, ", "))
				p.items(p.Action, p.Detail)
				return
			}
		}
	}
	if !changes {
		p.Action, p.Detail = HomeCurrent, "every copy is current"
		p.items("", "")
		return
	}
	var with []string
	for _, c := range p.Copies {
		if len(p.Updates(c.Host)) > 0 {
			with = append(with, c.Host)
		}
	}
	p.Action = HomeUpdate
	p.Detail = fmt.Sprintf("updated together, %s: %s", p.orderText(), "the replica's receivers first, its source last")
	if len(with) < len(p.Copies) {
		p.Detail += fmt.Sprintf(" (only %s changes: the other copies run the image already)", strings.Join(with, " and "))
	}
	p.items("", "")
}

// Hold holds the pair's update, every line of it, with why.
func (p *PairPlan) Hold(action, detail string) {
	p.Action, p.Detail, p.Items = action, detail, nil
	p.items(action, detail)
}

func (p PairPlan) orderText() string { return strings.Join(p.Order, ", then ") }

// items makes the pair's lines: one per image (compose service) across the copies, the first copy's that updates it, else the first's. A pair
// that is held holds every line, with its reason (action, detail); otherwise a line keeps its own action.
func (p *PairPlan) items(action, detail string) {
	at := map[string]int{}
	for _, c := range p.Copies {
		for _, it := range c.Plan.Items {
			k := itemName(it)
			i, seen := at[k]
			if !seen {
				it.Pair = []string{c.Host}
				at[k] = len(p.Items)
				p.Items = append(p.Items, it)
				continue
			}
			first := &p.Items[i]
			first.Pair = append(first.Pair, c.Host)
			if first.Action != HomeUpdate && it.Action == HomeUpdate {
				it.Pair = first.Pair
				*first = it
			}
		}
	}
	for i := range p.Items {
		it := &p.Items[i]
		switch {
		case action != "":
			it.Action, it.Detail = action, detail
		case it.Action == HomeUpdate && len(it.Pair) > 1:
			it.Detail = fmt.Sprintf("with its pair, %s: %s", p.orderText(), it.Detail)
		case len(it.Pair) == 1 && len(p.Copies) > 1:
			it.Detail = fmt.Sprintf("on %s only: %s", it.Pair[0], it.Detail)
		}
	}
}

func itemName(it HomeItem) string {
	if it.Compose == "" || it.Compose == it.Service {
		return it.Service
	}
	return it.Service + "/" + it.Compose
}

func shortDigest(from string) string {
	d := imageref.Digest(from)
	if len(d) > len("sha256:")+12 {
		return d[:len("sha256:")+12]
	}
	return d
}

var planStamp = regexp.MustCompile(`^\d{8}T\d{6}$`)

// PairID is the ID of a pair update started at now; every copy's update plan is update-<service>-<time> with the same time.
func PairID(service string, now time.Time) string {
	return "pair-" + service + "-" + now.UTC().Format("20060102T150405")
}

// PairStamp is the time part of a pair update's ID ("" when it is not one of service's).
func PairStamp(service, pairID string) string {
	stamp, ok := strings.CutPrefix(pairID, "pair-"+service+"-")
	if !ok || !planStamp.MatchString(stamp) {
		return ""
	}
	return stamp
}

// PairUpdateID is the ID of the update plan of one copy of a pair update, and PairRollbackID that of its rollback.
func PairUpdateID(service, stamp string) string   { return "update-" + service + "-" + stamp }
func PairRollbackID(service, stamp string) string { return "rollback-" + service + "-" + stamp }

// BudgetPair is how long a pair update may take, for the maintenance window every host keeps open meanwhile: each copy's update (BudgetAll of
// what changes there) and a rollback of each, since a failure of the last copy rolls back every one before it.
func (u Updater) BudgetPair(p PairPlan) time.Duration {
	d := 10 * time.Minute
	for _, c := range p.Copies {
		if items := p.Updates(c.Host); len(items) > 0 {
			d += 2 * u.BudgetAll(items, false)
		}
	}
	return d.Round(time.Minute)
}

// RollbackPlanFor is the plan that takes one copy of a pair back from an update that committed (updateID's plan, healthy on the new version)
// because a copy after it failed: stop its project, restore the data archived before the update (what the new version wrote is moved to
// <path>.hermes-undone-<stamp>), put the compose file back or point the tag at the old image again, start the old version and wait until it is
// healthy. The stop is its point of no return: undoing a rollback would start the new version again, so a failure after it needs a person. A stop
// that itself fails starts what it stopped again, on the new version and its data, which nothing has touched.
func (u Updater) RollbackPlanFor(id, updateID string, items []HomeItem) executor.Plan {
	s := u.Steps
	first := items[0]
	archive := u.Archive(updateID)
	stamp := strings.TrimPrefix(id, "rollback-")
	var steps []executor.Step
	var project, paths []string
	for _, it := range items {
		project = addAll(project, append([]string{it.Compose}, it.With...))
		paths = addAll(paths, it.Paths)
	}
	if u.Pages != "" {
		page := filepath.Join(u.Pages, first.Service)
		steps = append(steps, executor.Step{Name: "put up " + first.Service + "'s maintenance page",
			Do:   func(context.Context) error { return writePage(page, "Updating "+first.Service+"… back in a minute") },
			Undo: func(context.Context) error { return removePage(page) }})
	}
	stop := s.Stop(first.Dir, project...)
	stop.UndoFailed, stop.Commit = true, true
	stop.Redo = true // as in planForAll: carried on after a reboot, the copy may run again on the data that is being restored
	steps = append(steps, stop)
	if len(paths) > 0 {
		steps = append(steps, s.RestoreData(paths, archive, stamp))
	}
	for _, it := range items {
		switch as := tagAs(it.Ref); {
		case it.To != "":
			backup := u.ComposeBackup(updateID, it.File)
			steps = append(steps, executor.Step{Name: "put back " + it.File + " (" + it.Written + ")",
				Do: func(context.Context) error { return RestoreCompose(it.File, backup) }})
		case as != "":
			steps = append(steps, executor.Step{Name: "point " + as + " at " + Short(it.OldID) + " again",
				Do: func(ctx context.Context) error { return u.Tag(ctx, it.OldID, as) }})
		}
	}
	start := s.Start(first.Dir, project...)
	start.Undo, start.Redo = nil, true
	steps = append(steps, start)
	if u.Pages != "" {
		page := filepath.Join(u.Pages, first.Service)
		steps = append(steps, executor.Step{Name: "take down " + first.Service + "'s maintenance page", Do: func(context.Context) error { return removePage(page) }})
	}
	for _, w := range u.healthWaits(items) {
		w.Redo = true
		steps = append(steps, w)
	}
	return executor.Plan{ID: id, Named: true, Group: u.PlanGroup(first.Service), Kind: "update-rollback", Steps: steps}
}
