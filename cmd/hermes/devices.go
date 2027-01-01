// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/probe"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// setUpDevices gives a devices check its memory and its voice; db and notifier may be nil.
func setUpDevices(w *probe.DeviceWatch, db *state.DB, notifier *notify.Engine, self string) {
	if db != nil { // a nil *DB in the interface would not be nil
		w.Store = db
	}
	if notifier == nil {
		return
	}
	send := func(severity, title, body string) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := notifier.Send(ctx, notify.Message{Source: self + "/devices", Severity: severity, Title: title, Body: body}); err != nil {
			log.Printf("devices: notifying: %v", err)
		}
	}
	w.Tell = func(title, body string) { send(manifest.SeverityNotice, title, body) }
	w.Alert = func(title, body string, urgent bool) {
		severity := manifest.SeverityWarn
		if urgent {
			severity = manifest.SeverityCritical
		}
		send(severity, title, body)
	}
}

// runDevices lists the smart home devices this host's devices checks watch, and when they went offline and came back or a temperature passed a limit (docs/devices.md).
func runDevices(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "open":
			return devicesOpen(args[1:], stdout, stderr)
		case "close":
			return devicesClose(args[1:], stdout, stderr)
		case "windows":
			return devicesWindows(args[1:], stdout, stderr)
		}
	}
	fs := flag.NewFlagSet("devices", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, devicesUsage()) }
	asJSON := fs.Bool("json", false, "print JSON")
	limit := fs.Int("n", 20, "how many of the latest events to list (0: all)")
	path := fs.String("state", defaultStatePath(), "the state database")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || *limit < 0 {
		fmt.Fprint(stderr, devicesUsage())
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
	devices, err := db.Devices(ctx, "")
	if err != nil {
		return fail(err)
	}
	events, err := db.DeviceEvents(ctx, *limit)
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"devices": append([]state.Device{}, devices...), "events": append([]state.DeviceEvent{}, events...)}); err != nil {
			return fail(err)
		}
		return 0
	}
	if len(devices) == 0 {
		fmt.Fprintln(stdout, "no devices are watched here yet")
	}
	at := utcMinute
	for _, d := range devices {
		how := "online "
		if !d.Online {
			how = "offline"
		}
		line := fmt.Sprintf("%s  %s since %s  %s", d.Check, how, at(d.Since), d.Name)
		if !d.Down.IsZero() {
			line += ", unavailable since " + at(d.Down)
		}
		fmt.Fprintln(stdout, line)
	}
	if len(events) > 0 {
		fmt.Fprintln(stdout, "\nlatest events")
	}
	for _, e := range events {
		fmt.Fprintf(stdout, "%s  %-8s  %s (%s)\n", at(e.At), e.Event, e.Name, e.Check)
	}
	return 0
}
