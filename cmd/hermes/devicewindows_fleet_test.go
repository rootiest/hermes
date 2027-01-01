// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/probe"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const windowsManifest = `
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: witness, heartbeat_port: 8098}
  beta:  {tailnet: 100.64.0.2, role: worker, heartbeat_port: 8098, checks: {b: {kind: devices, target: "http://127.0.0.1:8123"}}}
  gamma: {tailnet: 100.64.0.3, role: standalone, platform: haos, heartbeat_port: 8098, checks: {g: {kind: devices, target: supervisor}}}
  delta: {tailnet: 100.64.0.4, role: worker}
`

type windowsSource struct{ sum string }

func (s windowsSource) Latest() *catalog.View {
	return &catalog.View{Snapshot: &catalog.Snapshot{Host: catalog.HostFacts{ManifestSHA256: s.sum}}}
}
func (windowsSource) ScanStatus() (time.Time, time.Time, error) { return time.Time{}, time.Time{}, nil }

func TestFleetDeviceWindows(t *testing.T) {
	now := time.Date(2027, 1, 1, 18, 0, 0, 0, time.UTC)
	devicesNow = func() time.Time { return now }
	oldURL := deviceWindowsURL
	t.Cleanup(func() { devicesNow, deviceWindowsURL = time.Now, oldURL })
	dir := t.TempDir()
	mf := filepath.Join(dir, "m.yaml")
	if err := os.WriteFile(mf, []byte(windowsManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Load(mf)
	if err != nil {
		t.Fatal(err)
	}
	// a state database that cannot be opened: the fleet's windows do not need this machine's
	broken := filepath.Join(dir, "broken.db")
	if err := os.WriteFile(broken, []byte("not a database, and long enough to be read as one that is broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sum := fileSHA256(mf)
	servers := map[string]*httptest.Server{}
	for _, h := range []string{"alpha", "beta", "gamma"} {
		db, err := state.Open(filepath.Join(dir, h+".db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		id, err := db.AddDeviceWindow(ctx, state.DeviceWindow{Check: "c", Device: "d", Name: h + " old", Covers: []string{"offline"}, Reason: "power", Starts: now, Opened: now})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.CloseDeviceWindow(ctx, id, now, state.WindowClosedByHand); err != nil {
			t.Fatal(err)
		}
		if _, err := db.AddDeviceWindow(ctx, state.DeviceWindow{Check: "c", Device: "d", Name: h + " lamp", Covers: []string{"offline"}, Reason: "power", Starts: now, Opened: now}); err != nil {
			t.Fatal(err)
		}
		pages := &probe.Server{Source: windowsSource{sum}, Self: h, DeviceWindows: deviceWindowsOf(m.Hosts[h], db)}
		servers[m.Hosts[h].Tailnet] = httptest.NewServer(pages.Handler())
		t.Cleanup(servers[m.Hosts[h].Tailnet].Close)
	}
	deviceWindowsURL = func(h manifest.Host) string { return servers[h.Tailnet].URL + "/devices/windows.json" }
	run := func(want int, args ...string) (string, string) {
		t.Helper()
		var out, errs bytes.Buffer
		if got := runDevices(append([]string{"windows", "--fleet", "--state", broken, "--manifest", mf}, args...), &out, &errs); got != want {
			t.Fatalf("%q: exit %d, want %d: %s%s", args, got, want, out.String(), errs.String())
		}
		return out.String(), errs.String()
	}

	out, errs := run(0)
	if want := "beta  #2 beta lamp: offline (power), since 2027-01-01 18:00 UTC, open-ended\ngamma  #2 gamma lamp: offline (power), since 2027-01-01 18:00 UTC, open-ended\n"; out != want || errs != "" {
		t.Errorf("open ones:\n%swant\n%sstderr %q", out, want, errs)
	}
	if out, _ := run(0, "--all"); strings.Count(out, "\n") != 4 || !strings.Contains(out, "beta  #1 beta old") || strings.Contains(out, "alpha") {
		t.Errorf("all: %s", out)
	}

	// one host away: it is named, and the others are still listed
	servers[m.Hosts["gamma"].Tailnet].Close()
	out, errs = run(1)
	if !strings.Contains(out, "beta  #2") || !strings.Contains(errs, "hermes: gamma: ") {
		t.Errorf("one away: %q, stderr %q", out, errs)
	}
	out, _ = run(1, "--json")
	var got []hostWindows
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 3 || got[0].Watching || !got[1].Watching || len(got[1].Windows) != 1 || got[2].Host != "gamma" || got[2].Error == "" {
		t.Errorf("JSON (%v): %s", err, out)
	}

	// another manifest than the hosts run
	if err := os.WriteFile(mf, []byte(windowsManifest+"# changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errs = run(1); !strings.Contains(errs, "is not the manifest in use on alpha, beta:") {
		t.Errorf("no note about the manifest: %q", errs)
	}
}
