// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/placement"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// fenceGroups are the real groups whose home is this host: each has a fence here (docs/rollout/failover.md, "The fence").
func fenceGroups(m *manifest.Manifest, self string) []string {
	var out []string
	for name, g := range m.FailoverGroups {
		if !g.Drill && g.Home == self && len(g.Backups) > 0 {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// composeDirOn is a service's compose directory on host, absolute.
func composeDirOn(m *manifest.Manifest, id, host, home string) string {
	d := m.Services[id].ComposeDir(host)
	if !filepath.IsAbs(d) {
		d = filepath.Join(home, d)
	}
	return filepath.Clean(d)
}

// fenceCopies are the group's copies running on this host: the running containers of the group's services' compose projects, narrowed to the compose
// services the group's receive block names (the hub stops only hub-support, the rest of its directory is not the group's).
func fenceCopies(m *manifest.Manifest, group, self, home string, docker dockeract.API) func(context.Context) ([]fence.Copy, error) {
	return func(ctx context.Context) ([]fence.Copy, error) {
		var out []fence.Copy
		err := eachCopy(ctx, m, group, self, home, docker, func(c fence.Copy, ct dockeract.Container) error {
			if ct.State == "running" {
				out = append(out, c)
			}
			return nil
		})
		return out, err
	}
}

// eachCopy calls f with each container of the group's copies on this host, running or not, until it fails.
func eachCopy(ctx context.Context, m *manifest.Manifest, group, self, home string, docker dockeract.API, f func(fence.Copy, dockeract.Container) error) error {
	cts, err := docker.Containers(ctx)
	if err != nil {
		return err
	}
	g := m.FailoverGroups[group]
	var only map[string][]string
	if g.Receive != nil {
		only = g.Receive.Containers
	}
	for _, id := range m.GroupServices(group) {
		dir := composeDirOn(m, id, self, home)
		for _, ct := range cts {
			svc := ct.Labels["com.docker.compose.service"]
			if svc == "" || filepath.Clean(ct.Labels["com.docker.compose.project.working_dir"]) != dir || !wanted(only[id], svc) {
				continue
			}
			if err := f(fence.Copy{Service: id, Dir: dir, Compose: svc}, ct); err != nil {
				return err
			}
		}
	}
	return nil
}

// containerStarted is when a container last started (a variable for the tests).
var containerStarted = func(ctx context.Context, id string) (time.Time, error) {
	out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.State.StartedAt}}", id).Output()
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, strings.TrimSpace(string(out)))
}

// copiesRan is failback.Backup.Ran: which of the group's copies runs on this host, or has run and stopped since a time.
func copiesRan(m *manifest.Manifest, group, self, home string) func(context.Context, time.Time) (string, error) {
	return func(ctx context.Context, since time.Time) (string, error) {
		var ran []string
		err := eachCopy(ctx, m, group, self, home, standbyDocker(), func(c fence.Copy, ct dockeract.Container) error {
			if ct.State == "running" {
				ran = append(ran, c.String()+" runs here")
				return nil
			}
			at, err := containerStarted(ctx, ct.ID)
			if err == nil && !at.Before(since) {
				ran = append(ran, c.String()+" ran here at "+at.UTC().Format("2006-01-02 15:04 UTC"))
			}
			return err
		})
		return strings.Join(ran, ", "), err
	}
}

func wanted(names []string, svc string) bool {
	if len(names) == 0 {
		return true
	}
	for _, n := range names {
		if n == svc {
			return true
		}
	}
	return false
}

// fenceStop stops the copies, one compose directory at a time (docker compose stop, which removes nothing).
func fenceStop(ctx context.Context, copies []fence.Copy) error {
	byDir := map[string][]string{}
	for _, c := range copies {
		byDir[c.Dir] = append(byDir[c.Dir], c.Compose)
	}
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	var failed []string
	for _, d := range dirs {
		if err := (executor.DockerCompose{}).Stop(ctx, d, byDir[d]...); err != nil {
			failed = append(failed, err.Error())
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%s", strings.Join(failed, "; "))
	}
	return nil
}

// fenceAsk asks a host whether it has the group's promoted marker and whether its copies run, now (fence.Spare).
func fenceAsk(m *manifest.Manifest, group string) func(context.Context, string) (fence.Said, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	return func(ctx context.Context, host string) (fence.Said, error) {
		gm, err := askMarker(ctx, m, client, host, group)
		s := fence.Said{Marker: gm.Present}
		switch gm.Copies {
		case placement.CopiesRun:
			s.Copies = fence.CopiesRun
		case placement.CopiesStopped:
			s.Copies = fence.CopiesStopped
		}
		return s, err
	}
}

// fenceFor builds one group's fence.
func fenceFor(m *manifest.Manifest, group, self, home string, db *state.DB, docker dockeract.API, send func(title, body string)) *fence.Fence {
	g := m.FailoverGroups[group]
	return &fence.Fence{
		Group: group, Home: g.Home, Backups: g.Backups, Mode: g.Fence, Params: fence.DefaultParams, DB: db,
		Copies: fenceCopies(m, group, self, home, docker), Stop: fenceStop, Ask: fenceAsk(m, group),
		Killed: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil },
		Notify: func(n fence.Note) {
			if send != nil {
				send(n.Title, n.Body)
			}
		},
		Record: func(ctx context.Context, kind, detail string) {
			if err := db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: group, At: time.Now().UTC(), Kind: kind, Detail: detail}); err != nil {
				log.Printf("fence: group %s: recording an event: %v", group, err)
			}
		},
		Logf: log.Printf,
	}
}

// backupFenceGroups are the real groups with more than one backup that this host is a backup of: each has a backup fence here (docs/rollout/second-backup.md, D3).
func backupFenceGroups(m *manifest.Manifest, self string) []string {
	var out []string
	for name, g := range m.FailoverGroups {
		if !g.Drill && len(g.Backups) > 1 && slices.Contains(g.Backups, self) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// backupFenceFor builds one group's fence on this backup.
func backupFenceFor(m *manifest.Manifest, group, self, home string, db *state.DB, docker dockeract.API, send func(title, body string)) *fence.Backup {
	g := m.FailoverGroups[group]
	return &fence.Backup{
		Group: group, Self: self, Home: g.Home, Backups: g.Backups, Mode: g.Fence, Params: fence.DefaultParams, DB: db,
		Marker: absUnder(home, m.GroupMarker(group)), Copies: fenceCopies(m, group, self, home, docker), Stop: fenceStop, Ask: fenceAsk(m, group),
		Killed: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil },
		Notify: func(n fence.Note) {
			if send != nil {
				send(n.Title, n.Body)
			}
		},
		Record: func(ctx context.Context, kind, detail string) {
			if err := db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: group, At: time.Now().UTC(), Kind: kind, Detail: detail}); err != nil {
				log.Printf("fence: group %s: recording an event: %v", group, err)
			}
		},
		Logf: log.Printf,
	}
}

// startFence runs a fence for each real group whose home is this host (docs/rollout/failover.md, "The fence"). It only ever stops copies, and only when the
// backup is heard to hold the group; a group's `fence: off` leaves it out and the default is a dry run.
func startFence(ctx context.Context, m *manifest.Manifest, self, home string, docker dockeract.API, e *notify.Engine) func() {
	groups, backups := fenceGroups(m, self), backupFenceGroups(m, self)
	if len(groups) == 0 && len(backups) == 0 {
		return func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("fence: %v; this host's copies are not fenced", err)
		return func() {}
	}
	var send func(title, body string)
	if e != nil {
		send = func(title, body string) {
			if _, err := e.Send(context.Background(), notify.Message{Source: self + "/fence", Severity: string(manifest.SeverityCritical), Title: title, Body: body}); err != nil {
				log.Printf("fence: notifying: %v", err)
			}
		}
	}
	for _, name := range groups {
		if m.FailoverGroups[name].Fence == fence.ModeOff {
			log.Printf("fence: group %s: off in the manifest", name)
			continue
		}
		mode := m.FailoverGroups[name].Fence
		if mode == "" {
			mode = fence.ModeDryRun
		}
		log.Printf("fence: group %s: %s; stops this host's copies only when %s is heard to hold the group", name, mode, strings.Join(m.FailoverGroups[name].Backups, " or "))
		go fenceFor(m, name, self, home, db, docker, send).Run(ctx)
	}
	// on a backup of a group with two: a promotion of its own that another backup's newer one superseded (docs/rollout/second-backup.md, D3)
	for _, name := range backups {
		mode := m.FailoverGroups[name].Fence
		if mode == fence.ModeOff {
			continue
		}
		if mode == "" {
			mode = fence.ModeDryRun
		}
		log.Printf("fence: group %s: %s on this backup; stops its copies and marks its marker superseded only when another backup's newer promotion holds the group", name, mode)
		go backupFenceFor(m, name, self, home, db, docker, send).Run(ctx)
	}
	return func() { db.Close() }
}

// failoverFence is `hermes failover fence <group>`: what the fence sees and would do now, read-only, whatever its mode.
func failoverFence(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover fence", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: the host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	dockerSocket := fs.String("docker", dockeract.DefaultSocket, "Docker socket")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: hermes failover fence <group>")
		return 2
	}
	group := fs.Arg(0)
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	g, ok := m.FailoverGroups[group]
	if !ok || g.Drill || len(g.Backups) == 0 {
		fmt.Fprintf(stderr, "hermes: %q is not a real failover group\n", group)
		return 1
	}
	if g.Home != self && !slices.Contains(backupFenceGroups(m, self), group) {
		fmt.Fprintf(stderr, "hermes: group %s's home is %s: its fence runs there, not on %s\n", group, g.Home, self)
		return 1
	}
	home, _ := os.UserHomeDir()
	if g.Home != self {
		return backupFenceStatus(m, group, self, home, *statePath, *dockerSocket, stdout, stderr)
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	f := fenceFor(m, group, self, home, db, dockeract.New(*dockerSocket), nil)
	ctx := context.Background()
	facts, err := f.Facts(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	mode := g.Fence
	if mode == "" {
		mode = fence.ModeDryRun
	}
	d := fence.Decide(facts, f.Params)
	fmt.Fprintf(stdout, "group %s: home %s, backups %s, fence %s\n", group, self, strings.Join(g.Backups, ", "), mode)
	fmt.Fprintf(stdout, "  the backup holds the group: %v (for %s)\n", facts.Promoted, facts.Now.Sub(facts.Since).Round(time.Second))
	if facts.Heard.IsZero() {
		fmt.Fprintln(stdout, "  last heard from the backup: never")
	} else {
		fmt.Fprintf(stdout, "  last heard from the backup: %s ago\n", facts.Now.Sub(facts.Heard).Round(time.Second))
	}
	fmt.Fprintf(stdout, "  this host's receive of the promotion holds the group: %v; kill switch: %v\n", facts.ReceiveHolds, facts.Killed)
	copies, err := f.Copies(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	names := make([]string, len(copies))
	for i, c := range copies {
		names[i] = c.String()
	}
	sort.Strings(names)
	fmt.Fprintf(stdout, "  copies running here: %s\n", orNone(names))
	if d.Stop && len(copies) > 0 {
		said, err := f.Ask(ctx, facts.Owner)
		if why := fence.Spare(facts.Owner, said, err); why != "" {
			d = fence.Decision{Why: why}
		}
	}
	if d.Stop && len(copies) > 0 {
		fmt.Fprintf(stdout, "decision: stop them (%s)", d.Why)
		if mode != fence.ModeOn {
			fmt.Fprintf(stdout, "; fence is %s, so it would not", mode)
		}
		fmt.Fprintln(stdout)
	} else {
		fmt.Fprintf(stdout, "decision: nothing to stop (%s)\n", d.Why)
	}
	return 0
}

// backupFenceStatus is `hermes failover fence <group>` on a backup of a group with two: what its fence sees and would do (read-only).
func backupFenceStatus(m *manifest.Manifest, group, self, home, statePath, socket string, stdout, stderr io.Writer) int {
	db, err := state.Open(statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	b := backupFenceFor(m, group, self, home, db, dockeract.New(socket), nil)
	ctx := context.Background()
	f, err := b.Facts(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	mode := m.FailoverGroups[group].Fence
	if mode == "" {
		mode = fence.ModeDryRun
	}
	fmt.Fprintf(stdout, "group %s: on its backup %s (of %s), fence %s\n", group, self, strings.Join(b.Backups, ", "), mode)
	fmt.Fprintf(stdout, "  a promotion of its own here (marker %s, not superseded): %v\n", b.Marker, f.Own)
	owner := f.Owner
	if owner == "" {
		owner = "not known yet"
	}
	fmt.Fprintf(stdout, "  the placement's owner: %s", owner)
	if !f.Heard.IsZero() {
		fmt.Fprintf(stdout, " (heard %s ago)", f.Now.Sub(f.Heard).Round(time.Second))
	}
	fmt.Fprintln(stdout)
	d := fence.DecideBackup(f, self, b.Home, b.Params)
	if d.Stop {
		said, err := b.Ask(ctx, f.Owner)
		if why := fence.Spare(f.Owner, said, err); why != "" {
			d = fence.Decision{Why: why}
		}
	}
	if d.Stop {
		fmt.Fprintf(stdout, "decision: stop its copies and mark its marker superseded (%s)", d.Why)
		if mode != fence.ModeOn {
			fmt.Fprintf(stdout, "; fence is %s, so it would not", mode)
		}
		fmt.Fprintln(stdout)
	} else {
		fmt.Fprintf(stdout, "decision: nothing (%s)\n", d.Why)
	}
	return 0
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}
