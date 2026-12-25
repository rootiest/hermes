// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const (
	plansUsage   = "usage: hermes failover plans [--json] [-n N] [--state FILE] [group]   (this host's plans, newest first; read-only)"
	resolveUsage = "usage: hermes failover resolve [--undo] <plan>   (on the backup the plan ran on; hermes failover plans lists them)"
)

// failoverPlans is `hermes failover plans [group]`: the promotions, failbacks and the rest this host has recorded, and how each ended.
func failoverPlans(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover plans", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the plans as JSON")
	n := fs.Int("n", 20, "at most this many (the newest)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	rest, err := parseInterspersed(fs, args)
	if err != nil || len(rest) > 1 {
		fmt.Fprintln(stderr, plansUsage)
		return 2
	}
	group := ""
	if len(rest) == 1 {
		group = rest[0]
	}
	if _, err := os.Stat(*statePath); err != nil {
		fmt.Fprintf(stderr, "hermes: no state database at %s\n", *statePath)
		return 1
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	plans, err := db.Plans(context.Background(), group, *n)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if *asJSON {
		type row struct {
			ID      string    `json:"id"`
			Group   string    `json:"group"`
			Kind    string    `json:"kind"`
			Steps   []string  `json:"steps"`
			Done    int       `json:"done"`
			Status  string    `json:"status"`
			Error   string    `json:"error,omitempty"`
			Created time.Time `json:"created"`
			Updated time.Time `json:"updated"`
		}
		out := []row{}
		for _, p := range plans {
			out = append(out, row(p))
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return 0
	}
	if len(plans) == 0 {
		fmt.Fprintln(stdout, "no plans are recorded here")
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PLAN\tSTATUS\tSTEPS\tBEGAN\tLAST STEP")
	for _, p := range plans {
		fmt.Fprintf(tw, "%s\t%s\t%d of %d\t%s\t%s\n", p.ID, p.Status, p.Done, len(p.Steps), p.Created.Format("2006-01-02 15:04 UTC"), p.Updated.Format("2006-01-02 15:04 UTC"))
	}
	tw.Flush()
	for _, p := range plans {
		if p.Error != "" && (p.Status == state.PlanFailed || p.Status == state.PlanRunning) {
			fmt.Fprintf(stdout, "%s: %s\n", p.ID, strings.ReplaceAll(executor.ErrorText(p.Error), "\n", "; "))
		}
	}
	return 0
}

// resolver ends a plan that no run can finish, by what this host holds: a person has put things right, or asks for its undo.
type resolver struct {
	db     *state.DB
	group  string
	self   string
	marker string                                          // the group's promoted marker here, absolute
	copies func(ctx context.Context) ([]fence.Copy, error) // the group's copies that run here
	target string                                          // the group's DNS target ("" for none)
	here   string                                          // this host's public address
	points func(ctx context.Context) (string, error)       // where the target points
	undo   func(ctx context.Context) error                 // undoes a promotion, also what a later run would keep
}

// resolve says what this host holds of the group and ends the plan accordingly: a promotion whose marker, copies and target are all here is done,
// one none of whose are here is undone, and the other way round for a failback. Anything between the two is refused: ending the record then would
// let the next plan start from a state no one knows.
func (r resolver) resolve(ctx context.Context, id string, undo bool, stdout, stderr io.Writer) int {
	refuse := func(f string, a ...any) int { fmt.Fprintf(stderr, "hermes: "+f+"\n", a...); return 1 }
	p, err := r.db.GetPlan(ctx, id)
	switch {
	case err != nil:
		return refuse("%v", err)
	case p == nil:
		return refuse("no plan %q here (hermes failover plans)", id)
	case !slices.Contains([]string{failback.KindPromote, failback.KindFailback, failback.KindMove}, p.Kind):
		return refuse("plan %s is a %s: only a promotion, a failback or a move is resolved here", id, p.Kind)
	case p.Status != state.PlanFailed && p.Status != state.PlanRunning:
		return refuse("plan %s ended %s: there is nothing to resolve", id, p.Status)
	case undo && p.Kind != failback.KindPromote:
		return refuse("--undo is for a promotion, and %s is a %s", id, p.Kind)
	}
	if undo {
		// what is undone is the group's last promotion
		plans, err := r.db.Plans(ctx, r.group, 100)
		if err != nil {
			return refuse("%v", err)
		}
		if i := slices.IndexFunc(plans, func(q state.Plan) bool { return q.Kind == p.Kind }); i >= 0 && plans[i].ID != id {
			return refuse("%s is not the group's last promotion, %s is: only that one can be undone", id, plans[i].ID)
		}
		if err := r.undo(ctx); err != nil {
			return refuse("%v", err)
		}
		fmt.Fprintf(stdout, "plan %s is undone: no copy of group %s runs here, its marker is gone and its target points home (the live decider has the home start its services again in a few minutes)\n", id, r.group)
		return 0
	}
	var here, away []string
	say := func(on bool, yes, no string) {
		if on {
			here = append(here, yes)
		} else {
			away = append(away, no)
		}
	}
	b, err := os.ReadFile(r.marker)
	if err != nil && !os.IsNotExist(err) {
		return refuse("the marker cannot be read: %v", err)
	}
	if by := executor.MarkerSuperseded(b); by != "" {
		return refuse("%s was superseded by %s's promotion: reconcile the writes only this host has, remove the marker, then resolve the plan", r.marker, by)
	}
	say(err == nil, "the marker "+r.marker+" is set", "the marker "+r.marker+" is not set")
	copies, err := r.copies(ctx)
	if err != nil {
		return refuse("the copies that run here cannot be read: %v", err)
	}
	names := make([]string, len(copies))
	for i, c := range copies {
		names[i] = c.String()
	}
	say(len(names) > 0, "copies run here: "+strings.Join(names, ", "), "no copy of the group runs here")
	if r.target != "" {
		at, err := r.points(ctx)
		if err != nil {
			return refuse("where %s points cannot be read: %v", r.target, err)
		}
		say(at == r.here, r.target+" points here", fmt.Sprintf("%s points at %s, not here", r.target, at))
	}
	for _, l := range append(slices.Clone(here), away...) {
		fmt.Fprintln(stdout, "  "+l)
	}
	if len(here) > 0 && len(away) > 0 {
		hint := ""
		if p.Kind == failback.KindPromote {
			hint = ", or let `hermes failover resolve --undo " + id + "` undo the promotion (what its copies here wrote is then replaced by the home's data)"
		}
		return refuse("group %s is neither wholly here nor wholly away: put right what differs first%s", r.group, hint)
	}
	status := state.PlanUndone
	if (len(here) > 0) == (p.Kind != failback.KindFailback) {
		status = state.PlanDone
	}
	done := map[string]int{state.PlanDone: len(p.Steps)}[status]
	if err := r.db.UpdatePlan(ctx, id, done, status, "", time.Now().UTC()); err != nil {
		return refuse("%v", err)
	}
	where := map[bool]string{true: r.self + " holds the group", false: "the group is not on " + r.self}[len(here) > 0]
	_ = r.db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: r.group, At: time.Now().UTC(), Kind: "resolve", Detail: "plan " + id + " is recorded as " + status + " by hand: " + where})
	fmt.Fprintf(stdout, "plan %s is recorded as %s: %s\n", id, status, where)
	return 0
}

// failoverResolve is `hermes failover resolve <plan>`: the way out for a plan the decider cannot finish itself.
func failoverResolve(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	undo := fs.Bool("undo", false, "undo the promotion, also a copy here that may hold writes: they are then replaced by the home's data")
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	rest, err := parseInterspersed(fs, args)
	if err != nil || len(rest) != 1 {
		fmt.Fprintln(stderr, resolveUsage)
		return 2
	}
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	p, err := db.GetPlan(ctx, rest[0])
	if err != nil || p == nil {
		fmt.Fprintf(stderr, "hermes: no plan %q here (hermes failover plans)\n", rest[0])
		return 1
	}
	if isUpdatePlan(*p) {
		fmt.Fprintf(stderr, "hermes: plan %s is an update's: `hermes update resolve %s` releases it\n", p.ID, strings.TrimPrefix(p.Group, update.LocalPrefix))
		return 1
	}
	g, ok := m.FailoverGroups[p.Group]
	if !ok || !slices.Contains(g.Backups, self) {
		fmt.Fprintf(stderr, "hermes: %s is not a backup of group %q\n", self, p.Group)
		return 1
	}
	// not while the decider runs the plan itself, and it waits meanwhile
	if _, on, err := failover.ReadDrill(failover.DrillPath(dataDir(), p.Group)); g.Drill && (on || err != nil) {
		fmt.Fprintf(stderr, "hermes: drill mode is on for group %s: `hermes failover drill end %s` first\n", p.Group, p.Group)
		return 1
	}
	release, err := lockFile(liveRunLock(p.Group), 5*time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: the decider is at work on group %s (%v): it may be finishing the plan, look again in a minute\n", p.Group, err)
		return 1
	}
	defer release()
	home, _ := os.UserHomeDir()
	plans := groupPlans{m: m, group: p.Group, self: self, home: home,
		report: func(context.Context) {}, // a step of the plan the decider recorded, and an undo runs none
		runner: &executor.Runner{DB: db, KillSwitch: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }, Logf: log.Printf}}
	r := resolver{db: db, group: p.Group, self: self, marker: absUnder(home, m.GroupMarker(p.Group)), copies: fenceCopies(m, p.Group, self, home, standbyDocker()),
		target: m.DNS.GroupTarget(p.Group), here: m.Hosts[self].Public,
		undo: func(ctx context.Context) error {
			if !g.Drill { // the live decider has the home start what its fence stopped meanwhile
				if err := failover.StartHomeLater(failover.QuiescedPath(dataDir(), p.Group), time.Now().UTC()); err != nil {
					return err
				}
			}
			return plans.abandon(ctx, failback.KindPromote, "undone by hand", true)
		}}
	if r.target != "" {
		dns := executor.CloudflareDNS{Token: edgeTokenFile(m, home), TTL: m.DNS.TargetTTL()}
		r.points = func(ctx context.Context) (string, error) { return dns.Address(ctx, r.target) }
	}
	return r.resolve(ctx, p.ID, *undo, stdout, stderr)
}

// abandon undoes what stands of the group's last plan of kind (executor.Runner.Abandon).
func (p groupPlans) abandon(ctx context.Context, kind, why string, force bool) error {
	build := failback.PromotePlan
	if kind == failback.KindFailback {
		build = failback.FailbackPlan
	}
	plan, err := build(p.backup())
	if err != nil {
		return err
	}
	res, err := p.runner.Abandon(ctx, plan, why, force)
	if err != nil {
		return err
	}
	if res.Status != state.PlanUndone {
		return fmt.Errorf("the undo of plan %s ended %s: %w", res.ID, res.Status, res.Err)
	}
	return nil
}
