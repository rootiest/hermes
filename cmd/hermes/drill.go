// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/approval"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// drillGroups are the drill groups this host runs: it decides them and is their first backup, where the plans run (asking another host to run
// them is not built).
func drillGroups(m *manifest.Manifest, self string) []string {
	var out []string
	for _, name := range sortedGroupNames(m) {
		g := m.FailoverGroups[name]
		if g.Drill && m.Decider(name) == self && len(g.Backups) > 0 && g.Backups[0] == self {
			out = append(out, name)
		}
	}
	return out
}

func sortedGroupNames(m *manifest.Manifest) []string {
	names := make([]string, 0, len(m.FailoverGroups))
	for n := range m.FailoverGroups {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// groupPlans runs a group's promotion and failback on this host for real (a drill group's, or a live group's): the same plans and executor, with this
// host's lending window and its key to ask the home to receive.
type groupPlans struct {
	m      *manifest.Manifest
	group  string
	self   string
	home   string
	lender *replicate.Lender
	sign   func(req *http.Request, body []byte, target string) error
	runner *executor.Runner
	report func(ctx context.Context) // the promotion's first step: the standby readiness check, told (nil: none)
}

// asker is how this host signs a request to the group's home.
func (p groupPlans) asker() failback.HTTPAsker {
	return failback.HTTPAsker{URL: func(h string) string { return peerBase(p.m.Hosts[h]) }, Sign: p.sign, Client: &http.Client{Timeout: 30 * time.Second}}
}

func (p groupPlans) backup() failback.Backup {
	steps := &executor.Steps{Home: p.home, Compose: executor.DockerCompose{}, Health: executor.DockerHealth, Root: executor.DockerRoot{}, HTTP: executor.HTTPAt}
	if p.m.Hosts[p.self].RAMMB > 0 {
		steps.Room = failback.RoomCheck(p.m, p.group, p.self)
	}
	if p.m.Cloudflare != nil { // pin and unpin the group's pool: the decider's token needs Edit (the shadow's only reads)
		steps.Pools = executor.CloudflarePools{Account: p.m.Cloudflare.Account, Token: tokenFile(p.m, p.home)}
	}
	if p.m.DNS != nil { // point the group's target (docs/flip.md, step 4) with this host's DNS token
		steps.DNS = executor.CloudflareDNS{Token: edgeTokenFile(p.m, p.home), TTL: p.m.DNS.TargetTTL()}
	}
	return failback.Backup{M: p.m, Group: p.group, Self: p.self, HomeDir: p.home, Steps: steps, StandbyReport: p.report, Lender: p.lender, UID: os.Getuid(), GID: os.Getgid(),
		Asker: p.asker(), Ran: copiesRan(p.m, p.group, p.self, p.home)}
}

// waitInstalls gives the installs that run on this host replicate.PromotedWait to end, all together.
func waitInstalls(ctx context.Context, services []string) {
	if err := replicate.WaitAllInstalls(ctx, filepath.Join(dataDir(), "replicas"), services, replicate.PromotedWait); err != nil {
		log.Printf("hermes: the promotion goes on without waiting any longer for: %v", err)
	}
}

func (p groupPlans) run(ctx context.Context, build func(failback.Backup) (executor.Plan, error)) error {
	b := p.backup()
	b.WaitInstalls = waitInstalls
	plan, err := build(b)
	if err != nil {
		return err
	}
	res, err := p.runner.Continue(ctx, plan)
	if err == nil && res.Status != state.PlanDone {
		err = fmt.Errorf("the plan ended %s: %w", res.Status, res.Err)
	}
	if err != nil {
		return planFailure(plan.Kind, res, err)
	}
	if len(res.Degraded) > 0 { // done and promoted, but some services did not start
		return &failover.DegradedPromotion{Failed: failureSteps(res.Degraded)}
	}
	return nil
}

// planFailure says what a failed plan means to the policy: Hermes stopped, or, of a failback, the home has the data, something here is not as it was, or
// all is. An error with none of these ran nothing.
func planFailure(kind string, res executor.Result, err error) error {
	switch {
	case errors.Is(err, executor.ErrStopped):
		return fmt.Errorf("%w (%w)", failover.ErrStopped, err)
	case kind != failback.KindFailback:
		return err
	case errors.Is(err, executor.ErrPastNoReturn):
		return fmt.Errorf("%w: %w", failover.ErrHomeHasIt, err)
	case res.Status == state.PlanFailed || res.Status == state.PlanRunning || errors.Is(err, executor.ErrNeedsPerson):
		return fmt.Errorf("%w: %w", failover.ErrNotUndone, err)
	case res.Status == state.PlanUndone:
		return fmt.Errorf("%w; %w", err, failover.ErrUndone)
	}
	return err
}

func failureSteps(f []executor.Failure) []string {
	out := make([]string, len(f))
	for i, x := range f {
		out[i] = x.Step
	}
	return out
}

// repair runs again the services the group's last promotion could not start (the plan's optional steps that failed), and says which started and
// which still would not. The zero result and no error: there is nothing to repair.
func (p groupPlans) repair(ctx context.Context) (failover.Repaired, error) {
	plan, err := failback.PromotePlan(p.backup())
	if err != nil {
		return failover.Repaired{}, err
	}
	res, err := p.runner.Repair(ctx, plan)
	if errors.Is(err, executor.ErrNothingToRepair) {
		return failover.Repaired{}, nil
	}
	if err != nil {
		return failover.Repaired{}, err
	}
	return failover.Repaired{Started: res.Repaired, Failed: failureSteps(res.Degraded)}, nil
}

// groupActions are what a decider on this host does for real for a group: the requests with their signed buttons, the answers pressed, the plans
// (which run here, on the group's first backup), the notices (at the severity severity gives) and the statuses Home Assistant clears its notification by.
func groupActions(m *manifest.Manifest, name, self, home string, e *notify.Engine, lender *replicate.Lender, db *state.DB, k *hostkey.Key,
	severity func(failover.Note) string) failover.Actions {
	ch := approval.Channel{Notify: e.Send, DB: db, Group: name, Self: self}
	killed := func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }
	plans := groupPlans{m: m, group: name, self: self, home: home, lender: lender, sign: hostSigner(k, self),
		runner: &executor.Runner{DB: db, KillSwitch: killed, Logf: log.Printf}}
	plans.report = standbyReporter(func(ctx context.Context) (standby.Report, error) {
		return daemonStandbyChecker(m, name, self, home, db).Run(ctx)
	}, name, self, func(title, body string, critical bool) {
		pri := "default"
		if critical {
			pri = "high"
		}
		if _, err := e.Send(context.Background(), notify.Message{Source: self + "/failover", Severity: severity(failover.Note{Title: title, Priority: pri}), Title: title, Body: body}); err != nil {
			log.Printf("failover: group %s: %v", name, err)
		}
	})
	return failover.Actions{
		Ask:      ch.Send,
		Answers:  ch.Answers,
		Promote:  func(ctx context.Context) error { return plans.run(ctx, failback.PromotePlan) },
		Failback: func(ctx context.Context) error { return plans.run(ctx, failback.FailbackPlan) },
		Repair:   plans.repair,
		Left: func(ctx context.Context, promoted bool) (failover.Left, string) {
			return failback.Unsettled(ctx, plans.runner, plans.backup(), promoted)
		},
		Abandon: func(ctx context.Context, kind failover.Kind) error {
			why := "the home answers again"
			if kind == failover.KindFailback {
				why = "the failback does not go on"
			}
			return plans.abandon(ctx, string(kind), why, false)
		},
		Unquiesce: func(ctx context.Context, ref string) error {
			return failback.QuiesceHome(ctx, plans.asker(), m.FailoverGroups[name].Home, name, ref, true, 3*time.Second, 3*time.Minute)
		},
		Notify: func(n failover.Note) {
			if _, err := e.Send(context.Background(), notify.Message{Source: self + "/failover", Severity: severity(n), Title: n.Title, Body: n.Body, Tags: n.Tags}); err != nil {
				log.Printf("failover: group %s: %v", name, err)
			}
		},
		Status: func(id, st string) {
			if err := ch.Status(id, st); err != nil {
				log.Printf("failover: group %s: status %s %s: %v", name, id, st, err)
			}
		},
	}
}

// startDrills runs the drill groups this host decides (docs/rollout/failover.md, M4d E4e). A drill group is judged only in drill mode, which `hermes failover
// drill` turns on; outside it the runner does nothing.
func startDrills(ctx context.Context, m *manifest.Manifest, self, home string, e *notify.Engine, lender *replicate.Lender) func() {
	groups := drillGroups(m, self)
	if len(groups) == 0 {
		return func() {}
	}
	if e == nil || lender == nil {
		log.Printf("drill: this host decides %v but has no notifications or no lending window: drills are off", groups)
		return func() {}
	}
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		log.Printf("drill: this host decides %v but has no host key to ask the home to receive: drills are off", groups)
		return func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("drill: %v; drills are off", err)
		return func() {}
	}
	for _, name := range groups {
		actions := groupActions(m, name, self, home, e, lender, db, k, func(failover.Note) string { return string(manifest.SeverityWarn) })
		cfg := policyConfig(m, name, self)
		cfg.Request, cfg.Failback, cfg.Remind = time.Minute, time.Minute, 2*time.Minute // as drill.env: a drill does not wait the real three minutes, nor an hour to be asked again
		d := &failover.Drill{Group: name, Config: cfg, File: failover.DrillPath(dataDir(), name), DB: db, Logf: log.Printf, Do: actions,
			NoPool: m.FailoverGroups[name].Check == nil || m.FailoverGroups[name].Check.Pool == ""}
		log.Printf("drill: group %s is a drill group this host decides: `hermes failover drill start %s` turns drill mode on", name, name)
		go d.Run(ctx)
	}
	return func() { db.Close() }
}

// failoverDrill turns drill mode on and off for a drill group, on its decider: start (the checks see the home as down), home (as healthy again,
// so the failback is asked for), end (drill mode off). Drill mode ends on its own after an hour.
func failoverDrill(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover drill", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: from the hostname)")
	dur := fs.Duration("for", failover.DrillFor, "how long drill mode lasts (start only; at most 2h)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 || (fs.Arg(0) != "start" && fs.Arg(0) != "home" && fs.Arg(0) != "end") || *dur <= 0 || *dur > 2*time.Hour {
		fmt.Fprintln(stderr, "usage: hermes failover drill [--for 60m] start|home|end <group>   (a drill group, on its decider)")
		return 2
	}
	verb, group := fs.Arg(0), fs.Arg(1)
	path := *mp
	if path == "" {
		path = defaultManifestPath()
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	self := *host
	if self == "" {
		if self = catalog.Self(m); self == "" {
			fmt.Fprintln(stderr, "hermes: this host is not in the manifest (use --host)")
			return 1
		}
	}
	g, ok := m.FailoverGroups[group]
	switch {
	case !ok:
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return 1
	case g.Drill && m.Decider(group) != self:
		fmt.Fprintf(stderr, "hermes: group %s is decided by %s: run this there\n", group, m.Decider(group))
		return 1
	case !g.Drill && !slices.Contains(m.Deciders(group), self):
		fmt.Fprintf(stderr, "hermes: group %s is decided by %v: run this on one of them (a drill on a later one takes those before it as unable to act)\n", group, m.Deciders(group))
		return 1
	}
	home, _ := os.UserHomeDir()
	if !g.Drill {
		// a real group is drilled through its live decider, so it must be Hermes's to decide; start also has the home stop its writers
		if _, on, err := failover.ReadTakeover(failover.TakeoverPath(dataDir(), group)); err != nil || !on {
			fmt.Fprintf(stderr, "hermes: Hermes does not decide group %s yet: `hermes failover takeover %s` first (a drill of it runs on the live decider)\n", group, group)
			return 1
		}
	}
	file := failover.DrillPath(dataDir(), group)
	cur, on, err := failover.ReadDrill(file)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	now := time.Now().UTC()
	on = on && now.Before(cur.Until)
	switch verb {
	case "start":
		if !g.Drill {
			if on {
				fmt.Fprintf(stderr, "hermes: drill mode is already on for group %s (until %s UTC): `drill end` first\n", group, cur.Until.Format("15:04"))
				return 1
			}
			if code := stopTheHome(m, group, self, home, stdout, stderr); code != 0 {
				return code
			}
		}
		err = failover.WriteDrill(file, failover.DrillMode{Home: failover.DrillDown, Until: now.Add(*dur)})
		if err == nil {
			fmt.Fprintf(stdout, "drill mode on for group %s until %s UTC: the checks see %s as down. A DRILL request comes in about a minute; Allow promotes on %s.\n",
				group, now.Add(*dur).Format("15:04"), g.Home, self)
		}
	case "home":
		if !on {
			fmt.Fprintf(stderr, "hermes: drill mode is not on for group %s: start it first\n", group)
			return 1
		}
		err = failover.WriteDrill(file, failover.DrillMode{Home: failover.DrillUp, Until: cur.Until})
		if err == nil {
			fmt.Fprintf(stdout, "the checks see %s as healthy again: a DRILL failback request comes in about a minute; Allow moves group %s home.\n", g.Home, group)
		}
	case "end":
		if err = os.Remove(file); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err == nil && on {
			if db, dberr := state.Open(defaultStatePath()); dberr != nil {
				fmt.Fprintf(stderr, "hermes: recording drill end: %v\n", dberr)
			} else {
				detail := "drill mode ended: the real checks judge the group again"
				if g.Drill {
					detail = "drill mode ended: nothing is judged until the next drill"
				}
				if rerr := db.RecordFailoverEvent(context.Background(), state.FailoverEvent{Group: group, At: now, Kind: "drill", Detail: detail}); rerr != nil {
					fmt.Fprintf(stderr, "hermes: recording drill end: %v\n", rerr)
				}
				_ = db.Close()
			}
		}
		if err == nil && !g.Drill {
			fmt.Fprintf(stdout, "drill mode off for group %s: its real checks judge it again. If nothing was promoted, the live decider has %s start its services again within a minute; if it is promoted, it asks to fail it back (`hermes failover events -g %s`).\n", group, g.Home, group)
		} else if err == nil {
			fmt.Fprintf(stdout, "drill mode off for group %s; `hermes failover report` shows what the drill did.\n", group)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	return 0
}

// stopTheHome is the first step of a drill of a real group: the group must be idle for Hermes, and the home stops its services (the plan a receive
// starts with), so that it and the promoted backup never write at once. The record that it did is what has them started again if the drill ends
// with nothing promoted. A non-zero code says why not, with nothing stopped.
func stopTheHome(m *manifest.Manifest, group, self, home string, stdout, stderr io.Writer) int {
	db, err := state.Open(defaultStatePath())
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	h, err := handoverFor(m, group, self, home, db)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	ctx := context.Background()
	if p := h.OpenProblems(ctx); len(p) > 0 {
		fmt.Fprintf(stderr, "hermes: group %s is not idle: %s\n", group, strings.Join(p, "; "))
		return 1
	}
	if _, on, err := failover.ReadQuiesced(failover.QuiescedPath(dataDir(), group)); err != nil || on {
		fmt.Fprintf(stderr, "hermes: group %s's home is still recorded as stopped by an earlier drill: the live decider starts it again when no drill is on (%v)\n", group, err)
		return 1
	}
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		fmt.Fprintln(stderr, "hermes: this host has no host key to ask the home with")
		return 1
	}
	plans := groupPlans{m: m, group: group, self: self, home: home, sign: hostSigner(k, self)}
	ref := "drill-q-" + time.Now().UTC().Format("20060102T150405")
	g := m.FailoverGroups[group]
	fmt.Fprintf(stdout, "asking %s to stop group %s's services (so nothing writes there during the drill)...\n", g.Home, group)
	if err := failback.QuiesceHome(ctx, plans.asker(), g.Home, group, ref, false, 2*time.Second, 5*time.Minute); err != nil {
		fmt.Fprintf(stderr, "hermes: %v (a plan that failed started what it had stopped again; check %s)\n", err, g.Home)
		return 1
	}
	return drillLastCopy(ctx, m, group, self, ref, drillCopy{
		Last: lastCopy(m, group, self, home, db, plans.sign),
		Start: func(ctx context.Context) error {
			return failback.QuiesceHome(ctx, plans.asker(), g.Home, group, ref, true, 2*time.Second, 5*time.Minute)
		},
		Record: func() error {
			return failover.WriteQuiesced(failover.QuiescedPath(dataDir(), group), failover.Quiesced{Since: time.Now().UTC(), Ref: ref})
		},
	}, stdout, stderr)
}

// drillCopy is what drillLastCopy does to the world: take one service's last copy from the stopped home, have the home start its services again,
// record that a drill stopped them.
type drillCopy struct {
	Last   func(ctx context.Context, service string) error
	Start  func(ctx context.Context) error
	Record func() error
}

// drillLastCopy follows the home's stop at a drill's start. A drill promotes the copy here, which is only as new as the replica's last install, so
// the stopped home's last copy is taken first, as a move does, and the promotion starts from what the home held when it stopped (found in group
// C's drill on Atlas, 2026-10-26: Allow came before the next scheduled install, and Atlas promoted a copy six minutes behind). The stop is recorded
// only after it, and drill mode turned on after that: a recorded stop with no drill on is one the live decider starts again, which it must not do
// while the copy is taken. If a copy fails there is no drill, and the home is asked to start again here (recorded only if that fails, for the live
// decider to retry). A service no replica installs here is promoted as it is, and said so.
func drillLastCopy(ctx context.Context, m *manifest.Manifest, group, self, ref string, do drillCopy, stdout, stderr io.Writer) int {
	g := m.FailoverGroups[group]
	for _, id := range m.GroupServices(group) {
		s := m.Services[id]
		if _, to := s.ReplicaHosts(); s.Replica == nil || !s.Replica.Install || !slices.Contains(to, self) {
			fmt.Fprintf(stdout, "  %s: no replica installs it here: the drill promotes the copy here as it is\n", id)
			continue
		}
		fmt.Fprintf(stdout, "taking %s's last copy from the stopped %s and installing it here...\n", id, g.Home)
		if err := do.Last(ctx, id); err != nil {
			fmt.Fprintf(stderr, "hermes: %s's last copy: %v. No drill: asking %s to start its services again...\n", id, err, g.Home)
			if serr := do.Start(ctx); serr != nil {
				_ = do.Record() // the live decider tries again every minute
				fmt.Fprintf(stderr, "hermes: starting them failed (%v): the live decider tries again within a minute\n", serr)
			}
			return 1
		}
		fmt.Fprintf(stdout, "  %s: the copy here is %s's last\n", id, g.Home)
	}
	if err := do.Record(); err != nil {
		fmt.Fprintf(stderr, "hermes: %s's services are stopped but this could not be recorded: %v (start them again by hand)\n", g.Home, err)
		return 1
	}
	fmt.Fprintf(stdout, "%s's services for group %s are stopped (request %s).\n", g.Home, group, ref)
	return 0
}
