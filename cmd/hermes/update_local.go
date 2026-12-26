// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const updateLocalUsage = `usage: hermes update [--dry-run] [--json] [--manifest FILE] [--host H] [--state FILE] all | <service>   (on the host that runs it)`

// localPendingPrefix starts the file that holds the update of a service outside the groups while its plan runs (beside update-<group>.json).
const localPendingPrefix = "update-service-"

// rollbackPendingPrefix starts the file that holds the rollback of a live pair's copy while its plan runs. An older Hermes does not know it, and must not
// take it for an update.
const rollbackPendingPrefix = "rollback-service-"

// localPendings are the pending files of the services outside the groups.
func localPendings() []string {
	var out []string
	for _, prefix := range []string{localPendingPrefix, rollbackPendingPrefix} {
		files, _ := filepath.Glob(filepath.Join(dataDir(), prefix+"*.json"))
		out = append(out, files...)
	}
	sort.Strings(out)
	return out
}

func localPendingPath(service string) string {
	return filepath.Join(dataDir(), localPendingPrefix+service+".json")
}

// localUpdate is what `hermes update` reads and does, injected so that the tests run it on fakes.
type localUpdate struct {
	m         *manifest.Manifest
	self      string
	home      string
	db        *state.DB
	planner   func(ids []string) *update.HomePlanner
	updater   update.Updater
	killed    func() bool
	maintPath string
	// home runs the update of a failover group's services this host is the home of (updateHome): their standby follows them.
	homeRun func(ctx context.Context, group string, only []string, apply bool, stdout, stderr io.Writer) int
	// homeResume carries on such a group's interrupted update and does nothing else.
	homeResume func(ctx context.Context, group string, stdout, stderr io.Writer) int
	// pairs coordinates the update of a live pair's copies (hermes #310); nil: a pair stays PAIRED, as before.
	pairs *pairRun
}

// updateLocal is `hermes update [--dry-run] all | <service>` (hermes #276; docs/rollout/failover.md, "Updating every service"): every service on this host within
// the tag its compose file names, one at a time, with the same plan, archive, health check and rollback as the home of a failover group, without
// the standby step. A failover group's service goes through its home's update, so that the standby still follows.
func updateLocal(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	dry := fs.Bool("dry-run", false, "print the plan of each service and change nothing")
	asJSON := fs.Bool("json", false, "with --dry-run: print the plans as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 || (*asJSON && !*dry) {
		fmt.Fprintln(stderr, updateLocalUsage)
		return 2
	}
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	home, _ := os.UserHomeDir()
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	return realLocalUpdate(m, self, home, db).run(context.Background(), fs.Arg(0), !*dry, *asJSON, stdout, stderr)
}

// realLocalUpdate is `hermes update` over the real Docker, compose, registry and state database (db, one handle for the groups' updates too), for
// the command and the scheduled update task alike.
func realLocalUpdate(m *manifest.Manifest, self, home string, db *state.DB) *localUpdate {
	return &localUpdate{m: m, self: self, home: home, db: db, updater: localUpdater(m, self, home), maintPath: defaultMaintenancePath(),
		pairs:  realPairRun(m, self, realPairAgent(m, self, home, db), db),
		killed: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil },
		planner: func(ids []string) *update.HomePlanner {
			return localPlanner(m, self, home, ids)
		},
		homeRun: func(ctx context.Context, group string, only []string, apply bool, stdout, stderr io.Writer) int {
			return updateHomeDB(ctx, m, group, self, db, only, apply, false, stdout, stderr)
		},
		homeResume: func(ctx context.Context, group string, stdout, stderr io.Writer) int {
			return newHomeRun(ctx, m, group, self, db).resume(ctx, stdout, stderr)
		}}
}

// allPlans is `hermes update --dry-run --json all`: every plan of the host.
type allPlans struct {
	Groups    []update.HomePlan `json:"groups,omitempty"`
	Local     update.HomePlan   `json:"local"`
	Pairs     []update.PairPlan `json:"pairs,omitempty"`
	Elsewhere map[string]string `json:"elsewhere,omitempty"`
}

func (l *localUpdate) run(ctx context.Context, target string, apply, asJSON bool, stdout, stderr io.Writer) int {
	if apply {
		held, release, ok := holdOrSay(ctx, l.self, stderr)
		if !ok {
			return 1
		}
		defer release()
		ctx = held
	}
	sc := update.ScopeOf(l.m, l.self)
	ids := sc.Local
	var groups []string
	if target == "all" {
		groups = sc.GroupNames()
	} else {
		_, known := l.m.Services[target]
		switch g := sc.GroupOf(target); {
		case !known:
			fmt.Fprintf(stderr, "hermes: the manifest has no service %q\n", target)
			return 1
		case g != "":
			return exitOf(l.homeRun(ctx, g, []string{target}, apply, stdout, stderr))
		case sc.Elsewhere[target] != "":
			fmt.Fprintf(stderr, "hermes: %s is not updated on %s: %s\n", target, l.self, sc.Elsewhere[target])
			return 1
		case !slices.Contains(sc.Local, target):
			fmt.Fprintf(stderr, "hermes: %s does not run on %s\n", target, l.self)
			return 1
		}
		ids = []string{target}
	}
	if asJSON {
		var out allPlans
		for _, g := range groups {
			p, err := groupPlan(ctx, l.m, g, l.self, l.home, nil)
			if err != nil {
				fmt.Fprintf(stderr, "hermes: group %s: %v\n", g, err)
				return 1
			}
			holdRejected(ctx, l.db, &p)
			out.Groups = append(out.Groups, p)
		}
		var only []string
		if target != "all" {
			only = ids
		}
		p, err := l.planner(ids).Plan(ctx, only)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		if target == "all" {
			holdRejected(ctx, l.db, &p)
		}
		out.Local, out.Pairs = l.withPairs(ctx, p, target != "all")
		if target == "all" {
			out.Elsewhere = sc.Elsewhere
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return 0
	}
	// the groups first, each through its home's update (its standby follows); the run goes on after a service that was rolled back and runs as
	// before, and stops at one that needs a person
	end := 0
	for _, g := range groups {
		if code := l.homeRun(ctx, g, nil, apply, stdout, stderr); code != 0 {
			if code != codeGoOn {
				return code
			}
			end = 1
		}
		fmt.Fprintln(stdout)
	}
	if code := l.local(ctx, ids, target != "all", apply, stdout, stderr); code != 0 {
		end = exitOf(code)
	}
	if target == "all" && len(sc.Elsewhere) > 0 {
		fmt.Fprintf(stdout, "\nnot updated here:\n")
		var names []string
		for id := range sc.Elsewhere {
			names = append(names, id)
		}
		sort.Strings(names)
		for _, id := range names {
			fmt.Fprintf(stdout, "  %s: %s\n", id, sc.Elsewhere[id])
		}
	}
	return end
}

// local plans the services outside the groups and, with apply, updates each UPDATE item in turn. named means the service was named: a service
// version_lock holds is then updated within its tag, as `--service` does for a group's, and one whose version was rolled back tries it again. Its
// code is codeGoOn when a service was rolled back and the run went on.
func (l *localUpdate) local(ctx context.Context, ids []string, named, apply bool, stdout, stderr io.Writer) int {
	code := 0
	if apply {
		if l.killed() {
			fmt.Fprintln(stderr, "hermes: not now: the kill switch is set")
			reportOf(ctx).note(l.self + ": not now: the kill switch is set")
			return 1
		}
		// an update a crash interrupted is carried on first, as it was planned
		if code = l.resume(ctx, stdout, stderr); code == 1 || (named && code != 0) { // a version just rolled back is not tried again at once
			return code
		}
	} else {
		found, _ := interruptedUpdates(ctx, l.db, nil)
		sayInterrupted(ctx, found, stdout)
	}
	var only []string
	if named {
		only = ids
	}
	plan, err := l.planner(ids).Plan(ctx, only)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if !named {
		holdRejected(ctx, l.db, &plan)
	}
	plan, pairs := l.withPairs(ctx, plan, named)
	reportOf(ctx).plan(plan)
	printHomePlan(stdout, plan)
	for _, pp := range pairs {
		printPairPlan(stdout, pp)
	}
	n := update.HomePlan{Items: localItems(plan.Items)}.Count(update.HomeUpdate)
	np := 0
	for _, pp := range pairs {
		if pp.Action == update.HomeUpdate {
			np++
		}
	}
	if !apply {
		switch {
		case n > 0 && np > 0:
			fmt.Fprintf(stdout, "\nNothing was changed: `hermes update %s` updates %d, one at a time, then %d pairs, every copy together.\n", map[bool]string{true: ids[0], false: "all"}[named], n, np)
		case n > 0:
			fmt.Fprintf(stdout, "\nNothing was changed: `hermes update %s` updates %d, one at a time.\n", map[bool]string{true: ids[0], false: "all"}[named], n)
		case np > 0:
			fmt.Fprintf(stdout, "\nNothing was changed: `hermes update %s` updates %d pairs, every copy together.\n", map[bool]string{true: ids[0], false: "all"}[named], np)
		default:
			fmt.Fprintln(stdout, "Nothing was changed.")
		}
		return 0
	}
	if n == 0 && np == 0 {
		fmt.Fprintln(stdout, "Nothing to update.")
		return code
	}
	win := &updateWindow{path: l.maintPath, reason: updateWindowReason(l.self)}
	defer win.close()
	for _, items := range update.Batches(localItems(plan.Items)) {
		svc := items[0].Service
		if stopBefore(ctx, svc, stderr) {
			return 1
		}
		if problems := l.problems(ctx, svc); len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintf(stderr, "hermes: %s: not now: %s\n", svc, p)
			}
			for _, it := range items {
				reportOf(ctx).outcome("", it, updRefused, strings.Join(problems, "; "))
			}
			code = codeGoOn // it waits for a person: the services after it do not
			continue
		}
		win.cover(l.updater.BudgetAll(items, false))
		// one plan per project, named after the service (as a group's are) so that its archives are pruned together however many images move
		id := "update-" + svc + "-" + time.Now().UTC().Format("20060102T150405")
		switch applyOne(ctx, l.updater, l.runner(), l.record(ctx, svc), localPendingPath(svc), pendingOf(id, items), stdout, stderr) {
		case updApplied:
		case updRolledBack:
			code = codeGoOn // it runs as before: the services after it have nothing to do with it
		default:
			return 1
		}
	}
	// each pair after this host's own services, in its own window over every copy's host (the run's own is closed first: a pair's would not
	// replace it, and it is sized for one service)
	win.close()
	for _, pp := range pairs {
		if pp.Action != update.HomeUpdate {
			continue
		}
		if stopBefore(ctx, pp.Service+"'s pair", stderr) {
			return 1
		}
		if l.killed() {
			fmt.Fprintln(stderr, "hermes: not now: the kill switch is set")
			reportOf(ctx).note(l.self + ": not now: the kill switch is set")
			return 1
		}
		result, detail := l.pairs.apply(ctx, pp, stdout, stderr)
		for _, it := range pp.Items {
			reportOf(ctx).outcome("", it, result, detail)
		}
		switch result {
		case updApplied:
		case updFailed:
			return 1
		default:
			code = codeGoOn
		}
	}
	if code != 0 {
		return code
	}
	fmt.Fprintf(stdout, "%s: every update is done.\n", l.self)
	return 0
}

// problems are the reasons a service outside the groups must not be updated now: a plan of it running, or its last one failed and needs a person.
func (l *localUpdate) problems(ctx context.Context, service string) []string {
	return localProblems(ctx, l.db, service)
}

// localProblems are those reasons in db (a pair update's copy asks the same, hermes #310).
func localProblems(ctx context.Context, db *state.DB, service string) []string {
	var p []string
	key := update.LocalGroup(service)
	if run, err := db.RunningPlan(ctx, key); err != nil {
		p = append(p, err.Error())
	} else if run != nil {
		p = append(p, "plan "+run.ID+" ("+run.Kind+") is running here")
	}
	if f := failedPlan(ctx, db, key); f != nil {
		p = append(p, needsPerson(f))
	}
	return p
}

// resume carries on every update of a service outside the groups that a crash interrupted (its record says running), and forgets the ones that
// never started.
func (l *localUpdate) resume(ctx context.Context, stdout, stderr io.Writer) int {
	runner, code := l.runner(), 0
	for _, f := range localPendings() {
		b, err := os.ReadFile(f)
		var p pendingUpdate
		if err == nil {
			err = json.Unmarshal(b, &p)
		}
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %s cannot be read (%v): look at it, and remove it once nothing is half-updated\n", f, err)
			code = 1
			continue
		}
		rec, err := runner.DB.GetPlan(ctx, p.ID)
		switch {
		case err != nil:
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		case rec == nil:
			_ = os.Remove(f) // its plan never started: it is planned afresh
			continue
		}
		if stopBefore(ctx, "the interrupted "+p.what()+" of "+labels(p.all()), stderr) {
			return 1
		}
		fmt.Fprintf(stdout, "carrying on the %s of %s that was interrupted (plan %s)\n", p.what(), labels(p.all()), p.ID)
		// the others are still carried on, however this one ends: a service one of them stopped is down until then
		apply := applyOne
		if p.Of != "" {
			apply = resumeTakeBack
		}
		switch apply(ctx, l.updater, runner, l.record(ctx, p.Item.Service), f, p, stdout, stderr) {
		case updApplied:
		case updRolledBack:
			if code == 0 {
				code = codeGoOn
			}
		default:
			code = 1
		}
	}
	return code
}

// resumeTakeBack carries on the rollback of a pair's copy that was cut off, and says how it ended as applyOne does: updRolledBack when the copy runs its
// version from before.
func resumeTakeBack(ctx context.Context, u update.Updater, runner *executor.Runner, record func(string), pending string, p pendingUpdate, stdout, stderr io.Writer) string {
	res, err := takeBack(ctx, u, runner, record, pending, p)
	if err == nil && res.Status == state.PlanDone {
		fmt.Fprintf(stdout, "%s is taken back to its version from before (plan %s)\n", labels(p.all()), p.ID)
		for _, it := range p.all() {
			reportOf(ctx).outcome(u.Group, it, updRolledBack, "taken back, since another copy of its pair could not be updated (plan "+p.ID+")")
		}
		return updRolledBack
	}
	if err == nil {
		err = res.Err
	}
	fmt.Fprintf(stderr, "hermes: taking %s back failed (plan %s): %v\n", labels(p.all()), p.ID, err)
	for _, it := range p.all() {
		reportOf(ctx).outcome(u.Group, it, updFailed, fmt.Sprintf("its rollback did not end (plan %s): %v", p.ID, err))
	}
	return updFailed
}

func (l *localUpdate) runner() *executor.Runner {
	return &executor.Runner{DB: l.db, KillSwitch: l.killed}
}

// record writes what happened to a service outside the groups as its event.
func (l *localUpdate) record(ctx context.Context, service string) func(string) {
	return func(detail string) {
		_ = l.db.RecordFailoverEvent(context.WithoutCancel(ctx), state.FailoverEvent{Group: update.LocalGroup(service), At: time.Now().UTC(), Kind: "update", Detail: detail})
	}
}

// localPlanner is the plan of the services outside the groups over the real compose, Docker and registry: the home's planner without a group,
// with the CI jobs (a runner waits for none to run) and the live hosts (a pair on shared data is not updated one copy at a time).
func localPlanner(m *manifest.Manifest, self, home string, ids []string) *update.HomePlanner {
	d := dockeract.New(dockeract.DefaultSocket)
	h := &update.HomePlanner{Self: self, Uses: update.LocalUses(m, self, home, ids, standby.ComposeCLI),
		Running: func(ctx context.Context, dir, compose string) (update.Running, error) {
			return runningOf(ctx, d, dir, compose)
		},
		Remote: remoteDigest,
		Locked: func(s string) string {
			if l := m.Services[s].VersionLock; l != nil {
				return l.Image
			}
			return ""
		},
		HealthHTTP: func(s string) string { return m.Services[s].Health.HTTP },
		HealthTCP:  healthTCP(m, self),
		Paths: func(s string) []string {
			var out []string
			for _, d := range m.Services[s].Data {
				if d.Path != "" && d.Volume == "" {
					out = append(out, filepath.Clean(d.Path))
				}
			}
			return out
		},
		Archive:   func(s string) []string { return m.Services[s].Update.Archive },
		NoArchive: func(s string) []string { return m.Services[s].Update.NoArchive },
		Compose:   standby.ComposeCLI, HomeDir: home,
		Jobs:   func(ctx context.Context) ([]string, error) { return ciJobs(ctx, d) },
		Live:   func(s string) []string { return update.LiveElsewhere(m, self, s) },
		Shares: func(s string) bool { return len(m.Services[s].Data) > 0 || m.Services[s].Replica != nil },
	}
	withVersions(h, m)
	h.MoveTags, h.ImageAt = true, update.ImageAt // a service outside the groups has one compose file to move: its own
	h.Copies = func(s string) []string { return m.Services[s].Fallbacks }
	return h
}

// localUpdater is the home's updater without a group: the plans are keyed by service and the archives kept in ~/.hermes-update/services.
func localUpdater(m *manifest.Manifest, self, home string) update.Updater {
	u := homeUpdater(m, "", self, home)
	d := dockeract.New(dockeract.DefaultSocket)
	u.Jobs = func(ctx context.Context) ([]string, error) { return ciJobs(ctx, d) }
	return u
}

// ciJobs are the CI job containers running on this host: Gitea's runner names each job's container GITEA-ACTIONS-TASK-... (the ci-volumes task's
// prefix). A job of a host-mode label runs inside the runner and has none; no runner here has one.
func ciJobs(ctx context.Context, d *dockeract.Client) ([]string, error) {
	cs, err := d.Containers(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range cs {
		if c.State == "running" && strings.HasPrefix(c.Name, "GITEA-ACTIONS-") {
			out = append(out, c.Name)
		}
	}
	return out, nil
}
