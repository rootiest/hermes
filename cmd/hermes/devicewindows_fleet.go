// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/probe"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// deviceWindowsOf reads a host's device windows for its heartbeat pages; nil on a host that runs no devices check.
func deviceWindowsOf(h manifest.Host, db *state.DB) func(context.Context, bool) ([]state.DeviceWindow, error) {
	watching := false
	for _, c := range h.Checks {
		watching = watching || c.Kind == manifest.CheckDevices
	}
	if !watching {
		return nil
	}
	return func(ctx context.Context, all bool) ([]state.DeviceWindow, error) {
		if db == nil {
			return nil, fmt.Errorf("the state database could not be opened")
		}
		if all {
			return db.DeviceWindows(ctx)
		}
		return db.OpenDeviceWindows(ctx, "")
	}
}

// deviceWindowsURL is where a host's device windows are read (tests point it elsewhere).
var deviceWindowsURL = func(h manifest.Host) string {
	return "http://" + net.JoinHostPort(h.Tailnet, strconv.Itoa(h.HeartbeatPort)) + "/devices/windows.json"
}

// hostWindows is one host's answer, or why there is none.
type hostWindows struct {
	probe.DeviceWindowsPage
	Error string `json:"error,omitempty"`
}

// fleetDeviceWindows lists the device windows of every host. It reads nothing of this machine but the manifest, so it runs on a device as well as on a host.
func fleetDeviceWindows(path string, all, asJSON bool, stdout, stderr io.Writer) int {
	if path == "" {
		if path = defaultManifestPath(); path == "" {
			fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v); use --manifest\n", manifestSearch())
			return 2
		}
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", path, err)
		return 1
	}
	var names []string
	for _, n := range sortedHostNames(m) {
		if m.Hosts[n].HeartbeatPort != 0 {
			names = append(names, n)
		}
	}
	answers := make([]hostWindows, len(names))
	client := &http.Client{Timeout: 10 * time.Second}
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			page, err := fetchDeviceWindows(client, deviceWindowsURL(m.Hosts[n]), all)
			if err != nil {
				answers[i].Error, page.Windows = err.Error(), []state.DeviceWindow{}
			}
			page.Host = n
			answers[i].DeviceWindowsPage = page
		}()
	}
	wg.Wait()

	rc, watching, listed := 0, 0, 0
	sum := fileSHA256(path)
	var others []string
	for _, a := range answers {
		if a.Error != "" {
			fmt.Fprintf(stderr, "hermes: %s: %s\n", a.Host, a.Error)
			rc = 1
		}
		if a.Watching {
			watching++
		}
		listed += len(a.Windows)
		if a.Manifest != "" && a.Manifest != sum {
			others = append(others, a.Host)
		}
	}
	if len(others) > 0 {
		fmt.Fprintf(stderr, "note: %s is not the manifest in use on %s: hosts may be missing here\n", path, strings.Join(others, ", "))
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(answers); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		return rc
	}
	now := devicesNow()
	for _, a := range answers {
		for _, w := range a.Windows {
			fmt.Fprintf(stdout, "%s  %s\n", a.Host, windowLine(w, now))
		}
	}
	switch {
	case listed > 0:
	case watching > 0:
		fmt.Fprintln(stdout, "no device windows")
	case rc == 0:
		fmt.Fprintln(stdout, "no host of this manifest runs a devices check")
	}
	return rc
}

func fetchDeviceWindows(c *http.Client, url string, all bool) (probe.DeviceWindowsPage, error) {
	var page probe.DeviceWindowsPage
	if all {
		url += "?all=1"
	}
	resp, err := c.Get(url)
	if err != nil {
		return page, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return page, fmt.Errorf("its Hermes does not serve device windows yet: deploy it")
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return page, fmt.Errorf("answered %s: %s", resp.Status, oneLine(string(b)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&page); err != nil {
		return probe.DeviceWindowsPage{}, fmt.Errorf("unreadable device windows: %w", err)
	}
	return page, nil
}
