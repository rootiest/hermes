// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"git.rootiest.dev/rootiest/hermes/internal/probe"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// devicesNow is the clock of the device window commands (a variable for the tests).
var devicesNow = time.Now

// maxWindowNotes bounds a window's notes: they are shown on one line.
const maxWindowNotes = 500

func utcMinute(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// devicesUsage lists what a window can cover and the reasons from the lists the check itself uses.
func devicesUsage() string {
	var b strings.Builder
	b.WriteString(`usage: hermes devices [-n N] [--json]                  the devices, and when they went offline and came back
       hermes devices open DEVICE --covers C[,C] --reason R [--notes TEXT] [--from TIME] [--for D | --until TIME] [--until-back]
                                                       open a device window: what it covers is known and not reported
       hermes devices close DEVICE|NUMBER              close a device's window
       hermes devices windows [--all] [--json]         the open windows; --all: the closed ones too
       hermes devices windows --fleet [--manifest FILE] [--all] [--json]
                                                       the windows of every host, from any machine on the tailnet

DEVICE is a name or an id from hermes devices. Without --for and --until a window is open-ended: it stays until it is closed, with a reminder every week.
--until-back closes it once the device has gone and is steadily online again. TIME is 22:00 (the next one), "2026-12-31 22:00" (this host's time zone) or
RFC 3339; D is 90m, 3h or 2d.

--covers:
`)
	for _, c := range probe.WindowCovers {
		fmt.Fprintf(&b, "  %-13s %s\n", c.Name, c.What)
	}
	b.WriteString("--reason:\n")
	for _, r := range probe.WindowReasons {
		fmt.Fprintf(&b, "  %-13s %s\n", r.Name, r.What)
	}
	b.WriteString("Every one takes --state FILE, the state database. docs/devices.md\n")
	return b.String()
}

// deviceFlags starts the flags of a device window command.
func deviceFlags(name string, stderr io.Writer) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("devices "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, devicesUsage()) }
	return fs, fs.String("state", defaultStatePath(), "the state database")
}

// parseMixed parses flags that may stand before and after the arguments, and returns the arguments.
func parseMixed(fs *flag.FlagSet, args []string) ([]string, error) {
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return rest, nil
		}
		rest, args = append(rest, fs.Arg(0)), fs.Args()[1:]
	}
}

func devicesOpen(args []string, stdout, stderr io.Writer) int {
	fs, path := deviceFlags("open", stderr)
	covers := fs.String("covers", "", "what is known and not to be reported, separated by commas")
	reason := fs.String("reason", "", "the category of why")
	notes := fs.String("notes", "", "what is going on, on one line")
	from := fs.String("from", "", "when it starts (default: now)")
	length := fs.String("for", "", "how long it lasts")
	until := fs.String("until", "", "when it ends")
	untilBack := fs.Bool("until-back", false, "close it once the device has gone and is steadily online again")
	rest, err := parseMixed(fs, args)
	if err != nil {
		return 2
	}
	bad := func(err error) int {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 2
	}
	if len(rest) != 1 {
		return bad(errors.New("devices open takes one device (a name with spaces needs quotes); see hermes devices -h"))
	}
	now := devicesNow()
	w, err := newDeviceWindow(now, *covers, *reason, *notes, *from, *length, *until, *untilBack)
	if err != nil {
		return bad(err)
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	db, err := state.Open(*path)
	if err != nil {
		return fail(err)
	}
	defer db.Close()
	ctx := context.Background()
	d, err := findDevice(ctx, db, rest[0])
	if err != nil {
		return fail(err)
	}
	w.Check, w.Device, w.Name = d.Check, d.ID, d.Name
	if w.ID, err = db.AddDeviceWindow(ctx, w); err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "opened %s\n", windowLine(w, now))
	return 0
}

// newDeviceWindow makes a window of what the command was given, all but its device.
func newDeviceWindow(now time.Time, covers, reason, notes, from, length, until string, untilBack bool) (state.DeviceWindow, error) {
	w := state.DeviceWindow{Starts: now, Opened: now, Reason: reason, UntilBack: untilBack, Notes: oneLine(notes)}
	for _, c := range strings.Split(covers, ",") {
		if c = strings.TrimSpace(c); c == "" || slices.Contains(w.Covers, c) {
			continue
		}
		if !slices.ContainsFunc(probe.WindowCovers, func(k probe.WindowCover) bool { return k.Name == c }) {
			return w, fmt.Errorf("--covers: %q is not one of %s", c, coverNames())
		}
		w.Covers = append(w.Covers, c)
	}
	if len(w.Covers) == 0 {
		return w, fmt.Errorf("--covers is needed: one or more of %s", coverNames())
	}
	i := slices.IndexFunc(probe.WindowReasons, func(r probe.WindowReason) bool { return r.Name == reason })
	if i < 0 {
		var names []string
		for _, r := range probe.WindowReasons {
			names = append(names, r.Name)
		}
		return w, fmt.Errorf("--reason is needed: one of %s", strings.Join(names, ", "))
	}
	if probe.WindowReasons[i].NeedsNotes && w.Notes == "" {
		return w, fmt.Errorf("--reason %s needs --notes", reason)
	}
	if n := len([]rune(w.Notes)); n > maxWindowNotes {
		return w, fmt.Errorf("--notes has %d characters, at most %d fit", n, maxWindowNotes)
	}
	if untilBack && (!slices.Contains(w.Covers, "offline") || slices.Contains(w.Covers, "false-online")) {
		return w, errors.New("--until-back needs --covers offline, without false-online: it waits for the device to come online")
	}
	var err error
	if from != "" {
		if w.Starts, err = parseWhen(from, now); err != nil {
			return w, fmt.Errorf("--from: %w", err)
		}
		if w.Starts.Before(now.Truncate(time.Minute)) {
			return w, errors.New("--from is in the past; leave it out to start now")
		}
	}
	switch {
	case length != "" && until != "":
		return w, errors.New("--for and --until both say when it ends: give one")
	case length != "":
		d, err := parseLength(length)
		if err != nil {
			return w, fmt.Errorf("--for: %w", err)
		}
		w.Ends = w.Starts.Add(d)
	case until != "":
		if w.Ends, err = parseWhen(until, w.Starts); err != nil {
			return w, fmt.Errorf("--until: %w", err)
		}
		if !w.Ends.After(w.Starts) {
			return w, errors.New("--until is not after the start")
		}
	case from != "":
		return w, errors.New("a window with --from is a timed one: add --for or --until")
	}
	return w, nil
}

func coverNames() string {
	var names []string
	for _, c := range probe.WindowCovers {
		names = append(names, c.Name)
	}
	return strings.Join(names, ", ")
}

// oneLine is a text without line breaks, control characters and runs of spaces.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
}

// parseLength reads 90m, 3h or 2d.
func parseLength(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var days int
		days, err = strconv.Atoi(n)
		if days > 3650 {
			return 0, fmt.Errorf("%s is too long; leave --for out for an open-ended window", s)
		}
		d = time.Duration(days) * 24 * time.Hour
	}
	if err != nil {
		return 0, fmt.Errorf("%q is not a duration (90m, 3h, 2d)", s)
	}
	if d < time.Minute {
		return 0, fmt.Errorf("%s is less than a minute", s)
	}
	return d, nil
}

// parseWhen reads a time: 22:00 is the next one after "after", in the host's time zone.
func parseWhen(s string, after time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04", s, after.Location()); err == nil {
		return t, nil
	}
	t, err := time.Parse("15:04", s)
	if err != nil {
		return time.Time{}, fmt.Errorf(`%q is not a time (22:00, "2026-12-31 22:00")`, s)
	}
	y, m, d := after.Date()
	at := time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, after.Location())
	if !at.After(after) {
		at = time.Date(y, m, d+1, t.Hour(), t.Minute(), 0, 0, after.Location())
	}
	return at, nil
}

// findDevice finds a watched device by its id or its name, whatever the case of its letters.
func findDevice(ctx context.Context, db *state.DB, which string) (state.Device, error) {
	list, err := db.Devices(ctx, "")
	if err != nil {
		return state.Device{}, err
	}
	var found []state.Device
	for _, d := range list {
		if d.ID == which {
			return d, nil
		}
		if strings.EqualFold(d.Name, oneLine(which)) {
			found = append(found, d)
		}
	}
	switch len(found) {
	case 0:
		return state.Device{}, fmt.Errorf("no device %q is watched on this host; hermes devices lists them", which)
	case 1:
		return found[0], nil
	}
	var ids []string
	for _, d := range found {
		ids = append(ids, d.ID+" ("+d.Check+")")
	}
	return state.Device{}, fmt.Errorf("%d devices are called %q; give the id: %s", len(found), which, strings.Join(ids, ", "))
}

func devicesClose(args []string, stdout, stderr io.Writer) int {
	fs, path := deviceFlags("close", stderr)
	rest, err := parseMixed(fs, args)
	if err != nil {
		return 2
	}
	if len(rest) != 1 {
		fmt.Fprintln(stderr, "hermes: devices close takes one device or window number; see hermes devices -h")
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	db, err := state.Open(*path)
	if err != nil {
		return fail(err)
	}
	defer db.Close()
	ctx := context.Background()
	open, err := db.OpenDeviceWindows(ctx, "")
	if err != nil {
		return fail(err)
	}
	which := strings.TrimPrefix(rest[0], "#")
	var found []state.DeviceWindow
	for _, w := range open {
		if strconv.FormatInt(w.ID, 10) == which {
			found = []state.DeviceWindow{w}
			break
		}
		if w.Device == which || strings.EqualFold(w.Name, oneLine(which)) {
			found = append(found, w)
		}
	}
	now := devicesNow()
	switch len(found) {
	case 0:
		return fail(fmt.Errorf("no open device window for %q; hermes devices windows lists them", rest[0]))
	case 1:
	default:
		fmt.Fprintf(stderr, "hermes: %d windows are open for %q; give the number:\n", len(found), rest[0])
		for _, w := range found {
			fmt.Fprintf(stderr, "  %s\n", windowLine(w, now))
		}
		return 1
	}
	closed, err := db.CloseDeviceWindow(ctx, found[0].ID, now, state.WindowClosedByHand)
	if err != nil {
		return fail(err)
	}
	if !closed {
		return fail(fmt.Errorf("window #%d has just closed by itself", found[0].ID))
	}
	fmt.Fprintf(stdout, "closed #%d %s\n", found[0].ID, found[0].Name)
	return 0
}

func devicesWindows(args []string, stdout, stderr io.Writer) int {
	fs, path := deviceFlags("windows", stderr)
	all := fs.Bool("all", false, "the closed ones too")
	asJSON := fs.Bool("json", false, "print JSON")
	fleet := fs.Bool("fleet", false, "the windows of every host, not only this machine's")
	manifestPath := fs.String("manifest", "", "with --fleet: the manifest that names the hosts (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	if rest, err := parseMixed(fs, args); err != nil {
		return 2
	} else if len(rest) > 0 {
		fmt.Fprintln(stderr, "hermes: devices windows takes no arguments, only flags")
		return 2
	}
	if *fleet {
		return fleetDeviceWindows(*manifestPath, *all, *asJSON, stdout, stderr)
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	db, err := state.Open(*path)
	if err != nil {
		return fail(err)
	}
	defer db.Close()
	ctx := context.Background()
	var list []state.DeviceWindow
	if *all {
		list, err = db.DeviceWindows(ctx)
	} else {
		list, err = db.OpenDeviceWindows(ctx, "")
	}
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(append([]state.DeviceWindow{}, list...)); err != nil {
			return fail(err)
		}
		return 0
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no device windows on this machine; --fleet lists every host's")
	}
	now := devicesNow()
	for _, w := range list {
		fmt.Fprintln(stdout, windowLine(w, now))
	}
	return 0
}

// windowLine is a window on one line, for the commands.
func windowLine(w state.DeviceWindow, now time.Time) string {
	since := "since"
	if w.Starts.After(now) {
		since = "starts"
	}
	s := fmt.Sprintf("#%d %s: %s (%s), %s %s, %s", w.ID, w.Name, strings.Join(w.Covers, ", "), w.Reason, since, utcMinute(w.Starts), probe.WindowEnd(w))
	if !w.Closed.IsZero() {
		s += fmt.Sprintf(", closed %s: %s", utcMinute(w.Closed), w.ClosedHow)
	}
	if w.Notes != "" {
		s += "; " + w.Notes
	}
	return s
}
