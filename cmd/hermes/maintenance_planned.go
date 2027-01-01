// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
)

// planReason is the reason of a planned window that was given none. It is never empty: an update run ends a window that still has the run's own reason.
const planReason = "planned maintenance"

// maintenancePlan keeps a window for later (docs/maintenance.md, "Planning a window"); the daemon's planWatch opens it.
func maintenancePlan(path string, now time.Time, from string, d time.Duration, reason string, notice *maintenance.Notice, reboot *maintenance.Reboot, stdout, stderr io.Writer) int {
	start, err := parseWhen(from, now)
	if err == nil && !start.After(now) {
		err = errors.New("it is in the past; leave it out to start now")
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: --from: %v\n", err)
		return 2
	}
	if reason = oneLine(reason); reason == "" {
		reason = planReason
	}
	p, err := maintenance.AddPlan(path, now, maintenance.Plan{Start: start, End: start.Add(d), Reason: reason, Notice: notice, Reboot: reboot})
	if err != nil {
		fmt.Fprintf(stderr, "hermes: nothing was planned: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "planned %s\n", planLine(p))
	return 0
}

// planLine is a planned window on one line.
func planLine(p maintenance.Plan) string {
	s := fmt.Sprintf("#%d from %s for %s%s", p.ID, utcMinute(p.Start), p.End.Sub(p.Start), reasonSuffix(p.Reason))
	if p.Notice != nil {
		s += fmt.Sprintf("; notice for %s: %s", strings.Join(p.Notice.To, ","), p.Notice.Text)
	}
	if p.Reboot != nil {
		s += "; closes itself after a reboot"
	}
	return s
}

// printPlans lists the planned windows, if there are any.
func printPlans(path string, stdout, stderr io.Writer) {
	plans, err := maintenance.Plans(path)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: the planned windows cannot be read: %v\n", err)
	}
	for _, p := range plans {
		fmt.Fprintf(stdout, "planned: %s\n", planLine(p))
	}
}

func maintenanceCancel(path string, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "hermes: maintenance cancel takes the number of one planned window; hermes maintenance status lists them")
		return 2
	}
	id, err := strconv.Atoi(strings.TrimPrefix(args[0], "#"))
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %q is not the number of a planned window\n", args[0])
		return 2
	}
	p, ok, err := maintenance.CancelPlan(path, id)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	case !ok:
		fmt.Fprintf(stderr, "hermes: no window #%d is planned; an open one ends with hermes maintenance done\n", id)
		return 1
	}
	fmt.Fprintf(stdout, "cancelled %s\n", planLine(p))
	return 0
}

// maintenanceHistory lists the windows that have ended, the newest first.
func maintenanceHistory(path string, limit int, asJSON bool, stdout, stderr io.Writer) int {
	if limit < 0 {
		fmt.Fprintln(stderr, "hermes: -n is not negative (0: all)")
		return 2
	}
	list, err := maintenance.History(path)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(append([]maintenance.Past{}, list...)); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		return 0
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no maintenance window has ended yet")
	}
	for _, p := range list {
		if p.How == maintenance.EndedNotOpen {
			fmt.Fprintf(stdout, "%s  %s%s\n", utcMinute(p.Started), p.How, reasonSuffix(p.Reason))
			continue
		}
		fmt.Fprintf(stdout, "%s  for %s, %s, held %d%s\n", utcMinute(p.Started), p.Ended.Sub(p.Started).Round(time.Second), p.How, p.Held, reasonSuffix(p.Reason))
		for _, k := range p.Kinds {
			fmt.Fprintf(stdout, "  %s\n", k)
		}
	}
	return 0
}

// rememberWindow keeps an ended window in the history. The ones Hermes opens to update services are not kept: there is one every night, and the task history
// has those runs.
func rememberWindow(path, statePath string, st maintenance.State, ended time.Time, how string) error {
	if st.Started.IsZero() || isUpdateWindow(st.Reason) {
		return nil
	}
	p := maintenance.Past{Started: st.Started, Ended: ended.UTC().Truncate(time.Second), How: how, Reason: st.Reason}
	if msgs, err := heldSince(statePath, st.Started); err == nil {
		n := 0
		for n < len(msgs) && !msgs[n].Created.After(ended) { // oldest first; a later window may have held the rest
			n++
		}
		p.Held, p.Kinds = n, heldKinds(msgs[:n])
	}
	return maintenance.Remember(path, p)
}

// planWatch is the daemon's part: it opens the planned windows when their time comes, and keeps a window that ended by itself in the history.
type planWatch struct {
	path, statePath, manifest string
	every                     time.Duration
	now                       func() time.Time
	told                      string    // the last problem logged, so that it is logged once
	kept                      time.Time // the start of the last ended window seen to
}

// planEvery is how late a planned window may open.
const planEvery = 15 * time.Second

func newPlanWatch(manifestPath string) *planWatch {
	return &planWatch{path: defaultMaintenancePath(), statePath: defaultStatePath(), manifest: manifestPath, every: planEvery, now: time.Now}
}

func (w *planWatch) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(w.every):
			w.tick()
		}
	}
}

func (w *planWatch) tick() {
	now := w.now()
	problem := ""
	if st, err := maintenance.Read(w.path, now); err == nil && st.Expired && !st.Started.Equal(w.kept) {
		if err := rememberWindow(w.path, w.statePath, st, st.Until, maintenance.EndedByTime); err != nil {
			problem = fmt.Sprintf("the window that ended is not in the history: %v", err)
		} else {
			w.kept = st.Started
		}
	}
	due, err := maintenance.DuePlans(w.path, now)
	if err != nil {
		problem = fmt.Sprintf("the planned windows cannot be read, so none opens: %v", err)
	}
	if problem != "" && problem != w.told {
		log.Printf("hermes: maintenance: %s", problem)
	}
	w.told = problem
	for _, p := range due {
		w.open(p, now)
	}
}

// open opens a planned window until its planned end. A window that is open already is taken over: it gets the planned one's reason and notice and the later end of
// the two.
func (w *planWatch) open(p maintenance.Plan, now time.Time) {
	if p.End.Sub(now) < maintenance.Min {
		log.Printf("hermes: maintenance: planned window #%d was over before Hermes ran: not opened", p.ID)
		if err := maintenance.Remember(w.path, maintenance.Past{Started: p.Start, Ended: p.End, How: maintenance.EndedNotOpen, Reason: p.Reason}); err != nil {
			log.Printf("hermes: maintenance: %v", err)
		}
		return
	}
	end := p.End
	if cur, _ := maintenance.Read(w.path, now); cur.Active && cur.Until.After(end) {
		end = cur.Until
	}
	out := logWriter{}
	if p.Reboot != nil {
		var err error
		if p.Reboot.BootID, err = maintenance.BootID(); err != nil {
			log.Printf("hermes: maintenance: planned window #%d will not close itself after a reboot: %v", p.ID, err)
			p.Reboot = nil
		}
	}
	log.Printf("hermes: maintenance: opening planned window #%d", p.ID)
	nf := noticeFlags{manifest: ptr(w.manifest), secrets: ptr("")}
	if code := openWindow(w.path, w.statePath, now, end.Sub(now), p.Reason, p.Notice, p.Reboot, nf, out, out); code != 0 {
		log.Printf("hermes: maintenance: opening planned window #%d exited %d", p.ID, code)
	}
}
