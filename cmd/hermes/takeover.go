// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// execCrontab is this user's crontab, read with the crontab command (the standby check looks for a prune in it).
type execCrontab struct{}

func (execCrontab) Read() (string, error) {
	var out, errb bytes.Buffer
	cmd := exec.Command("crontab", "-l")
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if strings.Contains(errb.String(), "no crontab") { // an empty crontab is not an error
			return "", nil
		}
		return "", fmt.Errorf("crontab -l: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// lockFile takes an exclusive flock on path (made if need be), polling for up to wait; failover.ErrLockBusy when it is still held (the live
// decider's run lock). The release lets go and closes the file.
func lockFile(path string, wait time.Duration) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			f.Close()
			return nil, err
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, failover.ErrLockBusy
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func absUnder(home, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(home, p)
}

// handoverFor builds the takeover of a group on this host; an error says why this host cannot do it.
func handoverFor(m *manifest.Manifest, group, self, home string, db *state.DB) (*failover.Handover, error) {
	g, ok := m.FailoverGroups[group]
	switch {
	case !ok:
		return nil, fmt.Errorf("no failover group %q", group)
	case g.Drill:
		return nil, fmt.Errorf("group %s is a drill group: its drills run in drill mode, never taken over", group)
	case !slices.Contains(m.Deciders(group), self):
		return nil, fmt.Errorf("group %s is decided by %v: run this there", group, m.Deciders(group))
	case !slices.Contains(g.Backups, self):
		return nil, fmt.Errorf("group %s's plans run on its backups %v, not here", group, g.Backups)
	case g.Check == nil || (m.Cloudflare == nil && g.Check.Pool != ""):
		return nil, fmt.Errorf("group %s has no check: Hermes could not judge it", group)
	}
	plan := shadowPlan(m, group, self, home)
	return &failover.Handover{
		Group: group, Marker: absUnder(home, m.GroupMarker(group)),
		File: failover.TakeoverPath(dataDir(), group), ReadyFile: failover.ReadyPath(dataDir(), group), By: takeoverBy(self),
		Killed:  func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil },
		Observe: probesFor(m, group, self, home).Observe,
		PlansBuild: func() error {
			if g.Check.Pool != "" { // the plans pin and unpin the pool: a decider with no token could ask and never act
				if _, err := tokenFile(m, home)(); err != nil {
					return fmt.Errorf("the Cloudflare token cannot be read: %w", err)
				}
			}
			if g.Check.Pool == "" && m.DNS.GroupTarget(group) != "" { // with no pool the target routes: the plans must be able to point it
				if _, err := edgeTokenFile(m, home)(); err != nil {
					return fmt.Errorf("the DNS token cannot be read: %w", err)
				}
			}
			for _, k := range []failover.Kind{failover.KindPromote, failover.KindFailback} {
				if _, err := plan(k); err != nil {
					return fmt.Errorf("%s: %w", k, err)
				}
			}
			return nil
		},
		Standby: func(ctx context.Context) ([]string, error) {
			rep, err := standbyChecker(m, group, self, home, db).Run(ctx)
			return takeoverProblems(rep, group), err
		},
		DB: db,
	}, nil
}

// takeoverProblems are what refuses a takeover in the standby's report: its failures, its image skew (hermes #139), and a home that could not be
// asked, so skew was not judged. A promotion only reports
// skew (with the home down, another version beats no service); at a takeover nothing is down, so the standby is synced first.
func takeoverProblems(rep standby.Report, group string) []string {
	p := rep.Problems()
	for _, r := range rep.With(standby.Warn) {
		switch r.Check {
		case "skew":
			p = append(p, fmt.Sprintf("%s: skew: %s (`hermes update services --sync-standby %s` pulls the home's)", r.Service, r.Detail, group))
		case standby.HomeUnasked: // skew not judged: no takeover on a guess
			p = append(p, "home: "+r.Detail)
		}
	}
	return p
}

// liveRunLock is the file a live run holds (failover.Live.Lock).
func liveRunLock(group string) string { return filepath.Join(dataDir(), "live-"+group+".lock") }

func takeoverBy(self string) string {
	if u, err := user.Current(); err == nil {
		return u.Username + "@" + self
	}
	return self
}

// failoverTakeover is `hermes failover takeover <group>`: Hermes decides the group from now on (docs/rollout/failover.md, M4e). With --check it only says whether
// that can happen now. There is no handback: the bash watchers it took over from are retired (docs/rollout/bash-failover-retirement.md).
func failoverTakeover(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover takeover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: the host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	check := fs.Bool("check", false, "only say whether it can be done now (read-only)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: hermes failover takeover [--check] <group>")
		return 2
	}
	group := fs.Arg(0)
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
	h, err := handoverFor(m, group, self, home, db)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	ctx := context.Background()
	if *check {
		problems := h.TakeoverProblems(ctx)
		if len(problems) == 0 {
			fmt.Fprintf(stdout, "group %s: a takeover can be done now\n", group)
			return 0
		}
		for _, p := range problems {
			fmt.Fprintf(stdout, "group %s: not now: %s\n", group, p)
		}
		return 1
	}
	if err := h.Takeover(ctx); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "group %s: Hermes decides it (events: hermes failover events -g %s)\n", group, group)
	return 0
}
