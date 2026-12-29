// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/hass/hasstest"
)

func TestChecksBluetooth(t *testing.T) {
	ok := hass.Bluetooth{Loaded: true, Scanners: 1, Scanning: 1}
	with := func(visible, connected int) hass.Bluetooth {
		b := ok
		b.Visible, b.Connected = visible, connected
		return b
	}
	for want, c := range map[string]struct {
		b   hass.Bluetooth
		err error
	}{
		"bt up 13ms 0 of 52 devices connected":                    {with(52, 0), nil},
		"bt up 13ms 1 of 1 device connected":                      {with(1, 1), nil},
		"bt up 13ms 0 of 0 devices connected":                     {ok, nil},
		"bt down Bluetooth is not set up in Home Assistant":       {hass.Bluetooth{}, nil},
		"bt down no Bluetooth adapter":                            {hass.Bluetooth{Loaded: true}, nil},
		"bt down adapter is not scanning":                         {hass.Bluetooth{Loaded: true, Scanners: 1}, nil},
		"bt unknown Home Assistant is not answering":              {hass.Bluetooth{}, errors.New("connection refused")},
		"bt unknown Home Assistant is starting":                   {hass.Bluetooth{}, hass.ErrStarting},
		"bt unknown Home Assistant refused the access token":      {hass.Bluetooth{}, hass.ErrAuth},
		"bt unknown Home Assistant refused to say (unauthorized)": {hass.Bluetooth{}, &hass.CommandError{Code: "unauthorized"}},
	} {
		env := Env{Bluetooth: func(context.Context, string) (hass.Bluetooth, time.Duration, error) {
			return c.b, 12*time.Millisecond + 300*time.Microsecond, c.err
		}}
		if got := RunChecks(context.Background(), []CheckSpec{{ID: "bt", Kind: "bluetooth", Target: "x"}}, env); len(got) != 1 || got[0] != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// The real client, against a fake Home Assistant: the token comes from the file ha-repairs uses, and a Supervisor target needs the add-on's token.
func TestBluetoothThroughTheAPI(t *testing.T) {
	srv := hasstest.New("tok")
	defer srv.Close()
	srv.Bluetooth = &hasstest.Bluetooth{Modes: map[string]string{"hci0": "active"}, Visible: []string{"A", "B"}, Connected: []string{"A"}}
	home := t.TempDir()
	run := func(target string) string {
		return RunChecks(context.Background(), []CheckSpec{{ID: "bt", Kind: "bluetooth", Target: target}}, DefaultEnv(home))[0]
	}
	if got := run(srv.URL); got != "bt unknown no access token for Home Assistant" {
		t.Errorf("no token file: %q", got)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config/hermes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config/hermes/ha-token"), []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run(srv.URL); !regexp.MustCompile(`^bt up \d+ms 1 of 2 devices connected$`).MatchString(got) {
		t.Errorf("got %q", got)
	}
	t.Setenv("SUPERVISOR_TOKEN", "")
	if got := run("supervisor"); got != "bt unknown no access token for Home Assistant" {
		t.Errorf("supervisor without a token: %q", got)
	}
}
