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
	"sort"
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
}

func (p groupPlans) backup() failback.Backup {
	steps := &executor.Steps{Home: p.home, Compose: executor.DockerCompose{}, Health: executor.DockerHealth, Root: executor.DockerRoot{}, HTTP: executor.HTTPAt}
	if p.m.Hosts[p.self].RAMMB > 0 {
		steps.Room = failback.RoomCheck(p.m, p.group, p.self)
	}
	return failback.Backup{M: p.m, Group: p.group, Self: p.self, HomeDir: p.home, Steps: steps, Lender: p.lender, UID: os.Getuid(), GID: os.Getgid(),
		Asker: failback.HTTPAsker{URL: func(h string) string { return peerBase(p.m.Hosts[h]) }, Sign: p.sign, Client: &http.Client{Timeout: 30 * time.Second}}}
}

func (p groupPlans) run(ctx context.Context, build func(failback.Backup) (executor.Plan, error)) error {
	plan, err := build(p.backup())
	if err != nil {
		return err
	}
	res, err := p.runner.Continue(ctx, plan)
	if err != nil {
		return err
	}
	if res.Status != state.PlanDone {
		return fmt.Errorf("the plan ended %s: %v", res.Status, res.Err)
	}
	return nil
}

// groupActions are what a decider on this host does for real for a group: the requests with their signed buttons, the answers pressed, the plans
// (which run here, on the group's first backup), the notices (at the severity severity gives) and the statuses Home Assistant clears its notification by.
func groupActions(m *manifest.Manifest, name, self, home string, e *notify.Engine, lender *replicate.Lender, db *state.DB, k *hostkey.Key,
	severity func(failover.Note) string) failover.Actions {
	ch := approval.Channel{Notify: e.Send, DB: db, Group: name, Self: self}
	killed := func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }
	plans := groupPlans{m: m, group: name, self: self, home: home, lender: lender, sign: hostSigner(k, self),
		runner: &executor.Runner{DB: db, KillSwitch: killed, Logf: log.Printf}}
	return failover.Actions{
		Ask:      ch.Send,
		Answers:  ch.Answers,
		Promote:  func(ctx context.Context) error { return plans.run(ctx, failback.PromotePlan) },
		Failback: func(ctx context.Context) error { return plans.run(ctx, failback.FailbackPlan) },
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

// startDrills runs the drill groups this host decides (docs/m4.md, M4d E4e). A drill group is judged only in drill mode, which `hermes failover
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
		cfg := policyConfig(m, name)
		cfg.Request, cfg.Failback = time.Minute, time.Minute // as drill.env: a drill does not wait the real three minutes
		d := &failover.Drill{Group: name, Config: cfg, File: failover.DrillPath(dataDir(), name), DB: db, Logf: log.Printf, Do: actions}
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
	case !g.Drill:
		fmt.Fprintf(stderr, "hermes: group %s is not a drill group (drill: true): drill mode is only for throwaway groups\n", group)
		return 1
	case m.Decider(group) != self:
		fmt.Fprintf(stderr, "hermes: group %s is decided by %s: run this there\n", group, m.Decider(group))
		return 1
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
		err = failover.WriteDrill(file, failover.DrillMode{Home: failover.DrillDown, Until: now.Add(*dur)})
		if err == nil {
			fmt.Fprintf(stdout, "drill mode on for group %s until %s UTC: the checks see %s as down. A DRILL request comes in about a minute; Allow promotes on %s.\n",
				group, now.Add(*dur).Format("15:04"), g.Home, g.Backups[0])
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
		if err == nil {
			fmt.Fprintf(stdout, "drill mode off for group %s; `hermes failover report` shows what the drill did.\n", group)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	return 0
}
