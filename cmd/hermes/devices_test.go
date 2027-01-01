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

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestDevicesCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	run := func(want int, args ...string) string {
		t.Helper()
		var out, errs bytes.Buffer
		if got := runDevices(append(args, "--state", path), &out, &errs); got != want {
			t.Fatalf("%q: exit %d, want %d: %s", args, got, want, errs.String())
		}
		return out.String()
	}
	if got := run(0); got != "no devices are watched here yet\n" {
		t.Errorf("none: %q", got)
	}
	if got := run(0, "--json"); !strings.Contains(got, `"devices": []`) || !strings.Contains(got, `"events": []`) {
		t.Errorf("none, as JSON: %s", got)
	}
	db, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, t0 := context.Background(), time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	ev := func(what string, at time.Time) state.DeviceEvent {
		return state.DeviceEvent{Check: "ma", Device: "1", Name: "TV", Event: what, At: at}
	}
	if err := db.SaveDevice(ctx, state.Device{Check: "ma", ID: "1", Name: "TV", Since: t0.Add(time.Hour)}, ev(state.DeviceOnline, t0), ev(state.DeviceOffline, t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveDevice(ctx, state.Device{Check: "ma", ID: "2", Name: "Lamp", Online: true, Since: t0, Down: t0.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	want := `ma  online  since 2026-12-01 06:00 UTC  Lamp, unavailable since 2026-12-01 08:00 UTC
ma  offline since 2026-12-01 07:00 UTC  TV

latest events
2026-12-01 07:00 UTC  offline   TV (ma)
2026-12-01 06:00 UTC  online    TV (ma)
`
	if got := run(0); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := run(0, "-n", "1"); strings.Contains(got, "online   TV") {
		t.Errorf("-n 1 lists more than the latest event:\n%s", got)
	}
	run(2, "extra")
}
