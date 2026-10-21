// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// maintNow is the clock of the maintenance commands (a variable for the tests).
var maintNow = time.Now

// useMaintenance has an engine hold its messages while this host's maintenance window is open (docs/maintenance.md). The file is read at each send, so a
// window opened or closed from the command line applies to a daemon that is already running.
func useMaintenance(e *notify.Engine) {
	path := defaultMaintenancePath()
	var (
		mu   sync.Mutex
		told string // the last problem reported, so a daemon with a bad file says so once and not at every send
	)
	e.Maintenance = func(now time.Time) maintenance.State {
		st, err := maintenance.Read(path, now)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			// fail open: an alert wrongly sent costs a glance, one wrongly held can cost an outage
			if err.Error() != told {
				told = err.Error()
				log.Printf("hermes: ignoring the maintenance file: %v", err)
			}
			return maintenance.State{}
		}
		told = ""
		return st
	}
}

const maintenanceUsage = `usage: hermes maintenance on <duration> [reason...]   hold this host's notifications below critical for 1m to 24h (30m, 2h, 1d)
       hermes maintenance off                         end the window now, and say what it held
       hermes maintenance status [--json]             is a window open, until when, and what it has held
       hermes maintenance active                      exit status 0 while a window is open, 1 when not (for scripts)

A window is per host and ends by itself. Messages of severity critical, messages with buttons and messages another host relayed here are sent as usual.
Flags: --state <file>  the state database (default ~/.local/share/hermes/state.db); docs/maintenance.md
`

func runMaintenance(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, maintenanceUsage)
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("maintenance "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", defaultStatePath(), "the state database, for the count of what a window held")
	asJSON := fs.Bool("json", false, "status: print JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	path := defaultMaintenancePath()
	now := maintNow()
	switch sub {
	case "on":
		return maintenanceOn(path, now, fs.Args(), stdout, stderr)
	case "off":
		return maintenanceOff(path, now, *statePath, stdout, stderr)
	case "status":
		return maintenanceStatus(path, now, *statePath, *asJSON, stdout, stderr)
	case "active":
		st, err := maintenance.Read(path, now)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
		}
		if st.Active {
			return 0
		}
		return 1
	case "help", "-h", "--help":
		fmt.Fprint(stdout, maintenanceUsage)
		return 0
	}
	fmt.Fprintf(stderr, "hermes: unknown maintenance command %q\n\n%s", sub, maintenanceUsage)
	return 2
}

func maintenanceOn(path string, now time.Time, rest []string, stdout, stderr io.Writer) int {
	if len(rest) == 0 {
		fmt.Fprint(stderr, "hermes: maintenance on needs a duration (30m, 2h, 1d)\n\n"+maintenanceUsage)
		return 2
	}
	d, err := maintenance.ParseDuration(rest[0])
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 2
	}
	prev, _ := maintenance.Read(path, now)
	st, err := maintenance.Open(path, now, d, strings.Join(rest[1:], " "))
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	verb := "on"
	if prev.Active {
		verb = "extended (it was open until " + clock(prev.Until) + ")"
	}
	fmt.Fprintf(stdout, "maintenance %s until %s (%s)%s\n", verb, clock(st.Until), d, reasonSuffix(st.Reason))
	return 0
}

func maintenanceOff(path string, now time.Time, statePath string, stdout, stderr io.Writer) int {
	st, err := maintenance.Read(path, now)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v (removing the file anyway)\n", err)
	}
	if err := maintenance.Close(path); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if !st.Active {
		fmt.Fprintln(stdout, "maintenance was not on")
		return 0
	}
	fmt.Fprintf(stdout, "maintenance off (it was open for %s)\n", now.Sub(st.Started).Round(time.Second))
	printHeld(stdout, statePath, st.Started)
	return 0
}

func maintenanceStatus(path string, now time.Time, statePath string, asJSON bool, stdout, stderr io.Writer) int {
	st, err := maintenance.Read(path, now)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v (treated as off)\n", err)
	}
	held := 0
	if st.Active || st.Expired {
		if msgs, err := heldSince(statePath, st.Started); err == nil {
			held = len(msgs)
		}
	}
	if asJSON {
		return printJSON(stdout, stderr, struct {
			maintenance.State
			File string `json:"file"`
			Held int    `json:"held"`
		}{st, path, held})
	}
	switch {
	case st.Active:
		fmt.Fprintf(stdout, "maintenance: on until %s (%s left), since %s%s\n", clock(st.Until), st.Remaining(now).Round(time.Second), clock(st.Started), reasonSuffix(st.Reason))
		fmt.Fprintf(stdout, "held so far: %d (hermes notify log)\n", held)
	case st.Expired:
		fmt.Fprintf(stdout, "maintenance: off (the window ended at %s%s); it held %d\n", clock(st.Until), reasonSuffix(st.Reason), held)
	default:
		fmt.Fprintln(stdout, "maintenance: off")
	}
	return 0
}

// heldSince reads the messages a window held from the state database; a host with no database held none.
func heldSince(statePath string, since time.Time) ([]state.NotifyMessage, error) {
	if _, err := os.Stat(statePath); err != nil {
		return nil, err
	}
	db, err := state.Open(statePath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.HeldSince(context.Background(), since)
}

// printHeld says what the window held back, grouped by what it was, so ending it is the moment the owner learns what they missed.
func printHeld(w io.Writer, statePath string, since time.Time) {
	msgs, err := heldSince(statePath, since)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(w, "(could not read what it held: %v)\n", err)
		}
		fmt.Fprintln(w, "held: 0")
		return
	}
	if len(msgs) == 0 {
		fmt.Fprintln(w, "held: 0")
		return
	}
	type group struct {
		line string
		n    int
		last time.Time
	}
	groups := map[string]*group{}
	for _, m := range msgs {
		title := m.Title
		if title == "" {
			title = firstLine(m.Body)
		}
		k := m.Severity + "\x00" + m.Source + "\x00" + title
		g := groups[k]
		if g == nil {
			g = &group{line: fmt.Sprintf("%s %s: %s", m.Severity, m.Source, title)}
			groups[k] = g
		}
		g.n++
		g.last = m.Created
	}
	list := make([]*group, 0, len(groups))
	for _, g := range groups {
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].last.After(list[j].last) })
	fmt.Fprintf(w, "held: %d\n", len(msgs))
	for i, g := range list {
		if i == 10 {
			fmt.Fprintf(w, "  ... and %d more kinds (hermes notify log)\n", len(list)-i)
			break
		}
		times := ""
		if g.n > 1 {
			times = fmt.Sprintf(" x%d", g.n)
		}
		fmt.Fprintf(w, "  %s%s\n", g.line, times)
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 80 {
		s = s[:77] + "..."
	}
	return s
}

func clock(t time.Time) string { return t.UTC().Format("15:04 UTC") }

func reasonSuffix(r string) string {
	if r == "" {
		return ""
	}
	return ": " + r
}
