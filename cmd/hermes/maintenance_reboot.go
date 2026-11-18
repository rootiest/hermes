// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// rebootWatch closes a window opened with `hermes maintenance on --until-reboot` once the host is back (docs/maintenance.md, "Closing after a reboot"). It runs
// once, when the daemon starts: a daemon that starts on the boot the window was opened on was restarted, not rebooted, and does nothing. On a later boot it waits
// for settle, then for the host's /problems to be empty on two checks in a row, and does what `hermes maintenance done` does. A window that ends first, or is closed
// or replaced by hand, ends the watch; the window's own end is then what stops holding alerts, as for any window.
type rebootWatch struct {
	path      string // the window file
	statePath string // for what the window held
	manifest  string // for the status page, when the window posted a notice or a completion
	// problems is what /problems says now; nil on a host with no heartbeat pages, which then waits for settle alone.
	problems func(context.Context) []string
	settle   time.Duration
	every    time.Duration
	now      func() time.Time
	// finish closes the window; nil: as `hermes maintenance done` does.
	finish func(rec maintenance.Reboot)
}

const (
	// rebootSettle is the least a host is given after the daemon starts before its window may close: long enough for Docker to start the containers it restarts,
	// whose absence /problems would not report yet.
	rebootSettle = 2 * time.Minute
	rebootEvery  = 30 * time.Second
)

func newRebootWatch(manifestPath string, problems func(context.Context) []string) *rebootWatch {
	return &rebootWatch{path: defaultMaintenancePath(), statePath: defaultStatePath(), manifest: manifestPath, problems: problems,
		settle: rebootSettle, every: rebootEvery, now: time.Now}
}

func (r *rebootWatch) run(ctx context.Context) {
	rec, err := maintenance.ReadReboot(r.path)
	if err != nil {
		log.Printf("hermes: maintenance: %v; the window will end at its time", err)
		return
	}
	if rec == nil {
		return
	}
	boot, err := maintenance.BootID()
	if err != nil {
		log.Printf("hermes: maintenance: cannot tell whether this host rebooted (%v); the window will end at its time", err)
		return
	}
	if boot == rec.BootID {
		return
	}
	start := r.now()
	log.Printf("hermes: maintenance: this host has rebooted; the window closes once its checks pass")
	clean := 0
	var last []string
	for {
		st, _ := maintenance.Read(r.path, r.now())
		now, _ := maintenance.ReadReboot(r.path)
		switch {
		case !st.Active:
			log.Printf("hermes: maintenance: the window ended before the host was healthy; it is not closed for it")
			maintenance.ClearReboot(r.path)
			return
		case now == nil || now.BootID != rec.BootID: // closed with done, or opened again: no longer this watch's
			return
		}
		if r.now().Sub(start) >= r.settle {
			var lines []string
			if r.problems != nil {
				lines = r.problems(ctx)
			}
			if len(lines) == 0 {
				clean++
			} else {
				clean = 0
				if !slices.Equal(lines, last) {
					log.Printf("hermes: maintenance: waiting for /problems to clear: %s", strings.Join(lines, "; "))
				}
			}
			last = lines
			if clean >= 2 {
				log.Printf("hermes: maintenance: the host is back and healthy; closing the window")
				r.close(*rec)
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.every):
		}
	}
}

func (r *rebootWatch) close(rec maintenance.Reboot) {
	if r.finish != nil {
		r.finish(rec)
		return
	}
	forD := rec.For
	if forD <= 0 {
		forD = defaultCompleteFor
	}
	nf := noticeFlags{notice: ptr(""), to: ptr(strings.Join(rec.To, ",")), severity: ptr(manifest.SeverityNotice), complete: ptr(rec.Complete), forD: &forD,
		manifest: ptr(r.manifest), secrets: ptr(""), untilReboot: ptr(false)}
	out := logWriter{}
	if code := maintenanceOff(r.path, r.now(), r.statePath, nf, out, out); code != 0 {
		log.Printf("hermes: maintenance: closing the window after the reboot exited %d", code)
	}
}

// logWriter sends what a command prints to the daemon's log, a line at a time.
type logWriter struct{}

func (logWriter) Write(p []byte) (int, error) {
	for _, l := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if l != "" {
			log.Printf("hermes: maintenance: %s", l)
		}
	}
	return len(p), nil
}
