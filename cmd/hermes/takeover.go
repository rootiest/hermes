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
	"strings"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// execCrontab is this user's crontab, read and written with the crontab command.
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

func (execCrontab) Write(s string) error {
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = strings.NewReader(s)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("crontab -: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// lockFile takes an exclusive flock on path (made if need be), polling for up to wait; failover.ErrLockBusy when it is still held. It is the same
// lock the bash watchers take with flock(1), so the two exclude each other. The release lets go and closes the file.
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

// keepCrontab writes a copy of the crontab before it is changed, in Hermes's data directory, and says where.
func keepCrontab(label, content string) (string, error) {
	dir := dataDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, "crontab.before-"+label+"."+time.Now().UTC().Format("20060102T150405Z"))
	return p, os.WriteFile(p, []byte(content), 0o600)
}

func absUnder(home, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(home, p)
}

// handoverFor builds the hand-over of a group on this host; an error says why this host cannot do it.
func handoverFor(m *manifest.Manifest, group, self, home string, db *state.DB) (*failover.Handover, error) {
	g, ok := m.FailoverGroups[group]
	switch {
	case !ok:
		return nil, fmt.Errorf("no failover group %q", group)
	case g.Drill:
		return nil, fmt.Errorf("group %s is a drill group: it has no bash watcher to take over from", group)
	case g.Watcher == nil:
		return nil, fmt.Errorf("group %s names no bash watcher in the manifest (failover_groups.%s.watcher)", group, group)
	case m.Decider(group) != self:
		return nil, fmt.Errorf("group %s is decided by %s: run this there", group, m.Decider(group))
	case len(g.Backups) == 0 || g.Backups[0] != self:
		return nil, fmt.Errorf("group %s's plans run on %s, not here", group, g.Backups[0])
	case g.Check == nil || m.Cloudflare == nil:
		return nil, fmt.Errorf("group %s has no check: Hermes could not judge it", group)
	}
	script := absUnder(home, g.Watcher.Script)
	plan := shadowPlan(m, group, self, home)
	return &failover.Handover{
		Group: group, Script: script, Dir: filepath.Dir(script), LockName: g.Watcher.LockName(), Marker: absUnder(home, m.GroupMarker(group)),
		File: failover.TakeoverPath(dataDir(), group), ReadyFile: failover.ReadyPath(dataDir(), group), RunLock: liveRunLock(group), By: takeoverBy(self),
		Killed:  func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil },
		Observe: probesFor(m, group, self, home).Observe,
		PlansBuild: func() error {
			if _, err := tokenFile(m, home)(); err != nil { // the plans pin and unpin the pool: a decider with no token could ask and never act
				return fmt.Errorf("the Cloudflare token cannot be read: %w", err)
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
		Crontab: execCrontab{}, Flock: lockFile, DB: db, Backup: keepCrontab,
	}, nil
}

// takeoverProblems are what refuses a takeover in the standby's report: its failures, and its image skew (hermes #139). A promotion only reports
// skew (with the home down, another version beats no service); at a takeover nothing is down, so the standby is synced first.
func takeoverProblems(rep standby.Report, group string) []string {
	p := rep.Problems()
	for _, r := range rep.With(standby.Warn) {
		if r.Check == "skew" {
			p = append(p, fmt.Sprintf("%s: skew: %s (`hermes update services --sync-standby %s` pulls the home's)", r.Service, r.Detail, group))
		}
	}
	return p
}

// liveRunLock is the file a live run holds (failover.Live.Lock) and a handback waits on.
func liveRunLock(group string) string { return filepath.Join(dataDir(), "live-"+group+".lock") }

func takeoverBy(self string) string {
	if u, err := user.Current(); err == nil {
		return u.Username + "@" + self
	}
	return self
}

// failoverTakeover is `hermes failover takeover|handback <group>`: Hermes decides the group instead of its bash watcher, or the other way round
// (docs/m4.md, M4e). With --check it only says whether that can happen now.
func failoverTakeover(verb string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: the host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	check := fs.Bool("check", false, "only say whether it can be done now (read-only)")
	wait := fs.Duration("wait", 90*time.Second, "how long to wait for a running watcher (takeover) or a live run in progress (handback)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "usage: hermes failover %s [--check] [--wait 90s] <group>\n", verb)
		return 2
	}
	group := fs.Arg(0)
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
	h.Wait = *wait
	ctx := context.Background()
	if *check {
		var problems []string
		if verb == "takeover" {
			problems = h.TakeoverProblems(ctx)
		} else {
			problems = h.HandbackProblems(ctx)
		}
		if len(problems) == 0 {
			fmt.Fprintf(stdout, "group %s: a %s can be done now\n", group, verb)
			return 0
		}
		for _, p := range problems {
			fmt.Fprintf(stdout, "group %s: not now: %s\n", group, p)
		}
		return 1
	}
	if verb == "takeover" {
		err = h.Takeover(ctx)
	} else {
		err = h.Handback(ctx)
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if verb == "takeover" {
		fmt.Fprintf(stdout, "group %s: the bash watcher's cron line is off and Hermes decides (events: hermes failover events -g %s)\n", group, group)
	} else {
		fmt.Fprintf(stdout, "group %s: Hermes no longer decides, and the bash watcher's cron line is back\n", group)
	}
	return 0
}
