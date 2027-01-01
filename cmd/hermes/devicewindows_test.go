// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/probe"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestDeviceWindowCommands(t *testing.T) {
	zone := time.FixedZone("here", -5*3600)
	now := time.Date(2026, 12, 30, 18, 30, 20, 0, zone)
	devicesNow = func() time.Time { return now }
	defer func() { devicesNow = time.Now }()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for id, name := range map[string]string{"d1": "Hall sensor", "d2": "Plug", "d3": "Plug"} {
		if err := db.SaveDevice(context.Background(), state.Device{Check: "ma", ID: id, Name: name, Online: true, Since: now}); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	run := func(want int, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if got := runDevices(append(args, "--state", path), &out, &out); got != want {
			t.Fatalf("%q: exit %d, want %d: %s", args, got, want, out.String())
		}
		return strings.TrimSpace(out.String())
	}
	is := func(got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
	is(run(0, "windows"), "no device windows on this machine; --fleet lists every host's")
	is(run(0, "open", "hall SENSOR", "--covers", "offline", "--reason", "relocation", "--until-back", "--notes", "to the\nattic"),
		"opened #1 Hall sensor: offline (relocation), since 2026-12-30 23:30 UTC, until it is back; to the attic")
	is(run(0, "open", "--covers", "offline,bad-data,offline", "--reason", "power", "--from", "22:00", "--for", "3h", "d2"),
		"opened #2 Plug: offline, bad-data (power), starts 2026-12-31 03:00 UTC, until 2026-12-31 06:00 UTC")
	is(run(0, "open", "d2", "--covers", "low-battery", "--reason", "battery", "--until", "08:00"),
		"opened #3 Plug: low-battery (battery), since 2026-12-30 23:30 UTC, until 2026-12-31 13:00 UTC")
	is(run(0, "open", "d3", "--covers", "offline", "--reason", "signal", "--from", "2027-01-02 10:00", "--until", "2027-01-03T10:00:00Z"),
		"opened #4 Plug: offline (signal), starts 2027-01-02 15:00 UTC, until 2027-01-03 10:00 UTC")
	if got := run(1, "open", "plug", "--covers", "offline", "--reason", "power"); !strings.Contains(got, "d2 (ma), d3 (ma)") {
		t.Errorf("a name two devices have: %s", got)
	}
	if got := run(1, "close", "Plug"); !strings.Contains(got, "#2 ") || !strings.Contains(got, "#3 ") {
		t.Errorf("several windows: %s", got)
	}
	is(run(0, "close", "#2"), "closed #2 Plug")
	is(run(0, "close", "hall sensor"), "closed #1 Hall sensor")
	run(1, "close", "hall sensor")
	if got := run(0, "windows"); strings.Count(got, "\n") != 1 || strings.Contains(got, "#1 ") {
		t.Errorf("open ones: %s", got)
	}
	if got := run(0, "windows", "--all"); strings.Count(got, "\n") != 3 || !strings.Contains(got, "closed 2026-12-30 23:30 UTC: by hand") {
		t.Errorf("all: %s", got)
	}
	if got := run(0, "windows", "--json"); !strings.Contains(got, `"covers": [`) {
		t.Errorf("JSON: %s", got)
	}

	ok := []string{"--covers", "offline", "--reason", "power"}
	for name, args := range map[string][]string{
		"no device":            ok,
		"two devices":          append([]string{"a", "b"}, ok...),
		"no covers":            {"d1", "--reason", "power"},
		"unknown cover":        {"d1", "--covers", "ofline", "--reason", "power"},
		"no reason":            {"d1", "--covers", "offline"},
		"unknown reason":       {"d1", "--covers", "offline", "--reason", "boredom"},
		"other without notes":  {"d1", "--covers", "offline", "--reason", "other", "--notes", " "},
		"back, not offline":    {"d1", "--covers", "low-battery", "--reason", "battery", "--until-back"},
		"back, never believed": {"d1", "--covers", "offline,false-online", "--reason", "signal", "--until-back"},
		"from without an end":  append([]string{"d1", "--from", "22:00"}, ok...),
		"from in the past":     append([]string{"d1", "--from", "2026-12-30 10:00", "--for", "1h"}, ok...),
		"two ends":             append([]string{"d1", "--for", "1h", "--until", "22:00"}, ok...),
		"ends before it":       append([]string{"d1", "--until", "2026-12-30 10:00"}, ok...),
		"no duration":          append([]string{"d1", "--for", "soon"}, ok...),
		"negative":             append([]string{"d1", "--for", "-2d"}, ok...),
		"notes too long":       append([]string{"d1", "--notes", strings.Repeat("a", 501)}, ok...),
	} {
		var out bytes.Buffer
		if got := runDevices(append([]string{"open", "--state", path}, args...), &out, &out); got != 2 {
			t.Errorf("%s: exit %d: %s", name, got, out.String())
		}
	}
	run(1, "open", "nobody", "--covers", "offline", "--reason", "power")
}

func TestDevicesHelpListsEveryCoverAndReason(t *testing.T) {
	u := devicesUsage()
	for _, c := range probe.WindowCovers {
		if !strings.Contains(u, "  "+c.Name+" ") {
			t.Errorf("no cover %s", c.Name)
		}
	}
	for _, r := range probe.WindowReasons {
		if !strings.Contains(u, "  "+r.Name+" ") {
			t.Errorf("no reason %s", r.Name)
		}
	}
}
