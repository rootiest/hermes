// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const updateUsage = "usage: hermes update services [--sync-standby] [--json] [--manifest FILE] [--host H] [--state FILE] <group>   (on the group's first backup)"

// runUpdate is `hermes update ...`.
func runUpdate(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "services" {
		fmt.Fprintln(stderr, updateUsage)
		return 2
	}
	return updateServices(args[1:], stdout, stderr)
}

// updateServices is `hermes update services <group>`: whether the standby holds the images its home runs, and with --sync-standby, pull the
// home's exactly (docs/m4.md, "Keeping the standby on the home's images"). It never moves the home and never touches a container.
func updateServices(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("update services", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	sync := fs.Bool("sync-standby", false, "pull the home's images here (by registry digest) and tag them as the compose files name them")
	asJSON := fs.Bool("json", false, "print the plan as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, updateUsage)
		return 2
	}
	group := fs.Arg(0)
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	g, ok := m.FailoverGroups[group]
	switch {
	case !ok:
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return 1
	case len(g.Backups) == 0 || g.Backups[0] != self:
		fmt.Fprintf(stderr, "hermes: %s is not group %s's first backup: run this on %s\n", self, group, g.Backups[0])
		return 1
	}
	home, _ := os.UserHomeDir()
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	if *sync {
		if problems := syncProblems(ctx, m, group, home, db); len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintf(stderr, "hermes: group %s: not now: %s\n", group, p)
			}
			return 1
		}
	}
	s := standbySyncer(m, group, self, home)
	plan, err := s.Plan(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if *sync {
		record := func(it update.Item) {
			_ = db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: group, At: time.Now().UTC(), Kind: "update",
				Detail: fmt.Sprintf("%s %s: %s", it.Action, it.Ref, it.Detail)})
		}
		if plan, err = s.Apply(ctx, plan, record); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(plan)
	} else {
		printUpdatePlan(stdout, plan, *sync)
	}
	if plan.Count(update.Failed) > 0 {
		return 1
	}
	return 0
}

// syncProblems are the reasons a sync must not run now: the kill switch, a drill, or a group that is not idle (promoted, a request open, a plan
// running or failed, the marker set). A promoted standby is serving: its images are the group's live ones.
func syncProblems(ctx context.Context, m *manifest.Manifest, group, home string, db *state.DB) []string {
	var p []string
	if _, err := os.Stat(defaultKillSwitch()); err == nil {
		p = append(p, "the kill switch is set")
	}
	if d, on, err := failover.ReadDrill(failover.DrillPath(dataDir(), group)); err != nil {
		p = append(p, err.Error())
	} else if on && time.Now().Before(d.Until) {
		p = append(p, "drill mode is on: `hermes failover drill end "+group+"` first")
	}
	h := &failover.Handover{Group: group, DB: db, Marker: absUnder(home, m.GroupMarker(group))}
	return append(p, h.OpenProblems(ctx)...)
}

// standbySyncer is the sync of a group on its first backup, over the real Docker, compose and home.
func standbySyncer(m *manifest.Manifest, group, self, home string) *update.Syncer {
	g := m.FailoverGroups[group]
	d := dockeract.New(dockeract.DefaultSocket)
	c := &standby.Checker{M: m, Group: group, Self: self, Home: home, Compose: standby.ComposeCLI}
	return &update.Syncer{Group: group, Home: g.Home, Self: self, Uses: c.Uses, HomeImages: homeImageSet(m, g.Home, group),
		Local: func(ctx context.Context) (map[string]string, error) {
			ims, err := d.Images(ctx)
			if err != nil {
				return nil, err
			}
			out := map[string]string{}
			for _, im := range ims {
				for _, t := range im.Tags {
					out[t] = im.ID
				}
			}
			return out, nil
		},
		Pull: func(ctx context.Context, from string) error {
			return dockerCLI(ctx, 15*time.Minute, "pull", "-q", from)
		},
		Tag: func(ctx context.Context, from, ref string) error {
			return dockerCLI(ctx, 30*time.Second, "tag", from, ref)
		},
	}
}

// dockerCLI runs the docker command (it has the registry logins), bounded.
func dockerCLI(ctx context.Context, limit time.Duration, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

func printUpdatePlan(w io.Writer, p update.Plan, synced bool) {
	fmt.Fprintf(w, "group %s: the standby %s against the home %s\n", p.Group, p.Self, p.Home)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "SERVICE\tIMAGE\t%s\t%s\tACTION\tDETAIL\n", strings.ToUpper(p.Home), strings.ToUpper(p.Self))
	for _, it := range p.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", it.Service, it.Ref, update.Short(it.HomeID), update.Short(it.LocalID), strings.ToUpper(it.Action), it.Detail)
	}
	tw.Flush()
	for _, u := range p.Unread {
		fmt.Fprintf(w, "not read: %s\n", u)
	}
	fmt.Fprintf(w, "\n%d images: %d match", len(p.Items), p.Count(update.Match))
	if synced {
		fmt.Fprintf(w, ", %d synced, %d failed", p.Count(update.Synced), p.Count(update.Failed))
	} else {
		fmt.Fprintf(w, ", %d to pull", p.Count(update.Pull))
	}
	fmt.Fprintf(w, ", %d to ship, %d not run by %s.", p.Count(update.Ship), p.Count(update.Unknown), p.Home)
	switch {
	case synced:
		fmt.Fprintln(w, " No container was touched: the next promotion starts the new images.")
	case p.Count(update.Pull) > 0:
		fmt.Fprintf(w, " Nothing was changed: `hermes update services --sync-standby %s` pulls them.\n", p.Group)
	default:
		fmt.Fprintln(w, " Nothing was changed.")
	}
}
