// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const moveUsage = "usage: hermes failover move [--plan] <group>   (on the group's first backup: move the group here, docs/rollout/gitea-move.md)"

// failoverMove is `hermes failover move <group>`: a planned move of the group to this host, its first backup (docs/rollout/gitea-move.md, P2). The owner's
// command: the home stops the group's services, their last copy is taken and installed here, they start here, and the group's DNS target is
// pointed here. --plan lists the steps and runs none.
func failoverMove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover move", flag.ContinueOnError)
	fs.SetOutput(stderr)
	only := fs.Bool("plan", false, "list the steps, run none")
	manifestPath := fs.String("manifest", "", "the manifest (default: this host's)")
	rest, err := parseInterspersed(fs, args)
	if err != nil || len(rest) != 1 {
		fmt.Fprintln(stderr, moveUsage)
		return 2
	}
	group := rest[0]
	mp := firstNonEmpty(*manifestPath, defaultManifestPath())
	m, err := loadManifest(mp)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	self := catalog.Self(m)
	g, ok := m.FailoverGroups[group]
	switch {
	case !ok:
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return 1
	case len(g.Backups) == 0 || g.Backups[0] != self:
		fmt.Fprintf(stderr, "hermes: a move runs on the group's first backup, %v, not here (%s)\n", g.Backups, self)
		return 1
	}
	// a group the live decider judges could be asked to fail back the moment its home stops answering: a move is for a group no decider acts on
	if _, taken, err := failover.ReadTakeover(failover.TakeoverPath(dataDir(), group)); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	} else if taken {
		fmt.Fprintf(stderr, "hermes: group %s is taken over by Hermes's decider here: a move is for a group no decider acts on (`hermes failover takeover --undo %s` first)\n", group, group)
		return 1
	}
	home, _ := os.UserHomeDir()
	db, err := state.Open(defaultStatePath())
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	if why := staleMarker(context.Background(), m, group, home, db); why != "" {
		fmt.Fprintf(stderr, "hermes: %s\n", why)
		return 1
	}
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		fmt.Fprintln(stderr, "hermes: this host has no host key to ask the home with")
		return 1
	}
	killed := func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }
	p := groupPlans{m: m, group: group, self: self, home: home, sign: hostSigner(k, self),
		runner: &executor.Runner{DB: db, KillSwitch: killed, Logf: log.Printf}}
	build := func(b failback.Backup) (executor.Plan, error) {
		b.Quiet = p.asker()
		b.LastCopy = lastCopy(m, group, self, home, db, p.sign)
		return failback.MovePlan(b)
	}
	plan, err := build(p.backup())
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "move of group %s from %s to %s: %s\n", group, g.Home, self, failback.Describe(plan))
	if *only {
		return 0
	}
	if err := p.run(context.Background(), build); err != nil {
		fmt.Fprintf(stderr, "hermes: the move: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "group %s runs here now. Next: the manifest's group %s gets home %s (docs/rollout/gitea-move.md, P3), and a deploy.\n", group, group, self)
	return 0
}

// lastCopy is a move's last copy of one service: the stopped home asked to take a generation now (signed POST /v1/replica/<svc>/now), then that
// generation installed here at once, with no byte bound (what is left to copy is what changed since the last scheduled install).
func lastCopy(m *manifest.Manifest, group, self, home string, db *state.DB, sign func(*http.Request, []byte, string) error) func(context.Context, string) error {
	client := &http.Client{Timeout: 10 * time.Minute}
	return func(ctx context.Context, service string) error {
		owner := m.FailoverGroups[group].Home
		asked := time.Now()
		body := []byte("{}")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, peerBase(m.Hosts[owner])+"/v1/replica/"+url.PathEscape(service)+"/now", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if err := sign(req, body, owner); err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("asking %s for its last copy of %s: %w", owner, service, err)
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("asking %s for its last copy of %s: %s: %s", owner, service, resp.Status, bytes.TrimSpace(msg))
		}
		f := replicaFallbackFor(m, self, home)
		if f == nil {
			return fmt.Errorf("this host keeps no replica of %s", service)
		}
		f.State = db
		f.Sign = sign
		f.Logf = log.Printf
		// a second of slack: the owner's clock and this host's
		return f.InstallNow(ctx, service, asked.Add(-time.Second), replicate.TreeOptions{Apply: true, Large: true})
	}
}

// staleMarker says why a move must not start: the group's promoted marker is already here, but no move of the group is under way to resume (a
// running one, or one that failed past its point of no return). Copies may run here from an earlier promotion, and the move's last copy would be
// installed under them. "" is no reason.
func staleMarker(ctx context.Context, m *manifest.Manifest, group, home string, db *state.DB) string {
	marker := absUnder(home, m.GroupMarker(group))
	if _, err := os.Stat(marker); err != nil {
		return ""
	}
	if running, err := db.RunningPlan(ctx, group); err == nil && running != nil && running.Kind == failback.KindMove {
		return ""
	}
	if last, err := db.Plans(ctx, group, 1); err == nil && len(last) == 1 && last[0].Kind == failback.KindMove && last[0].Status == state.PlanFailed {
		return ""
	}
	return fmt.Sprintf("group %s's promoted marker %s is already here, and no move of it is under way: the group is promoted here already (clear the marker only if it is not)", group, marker)
}
