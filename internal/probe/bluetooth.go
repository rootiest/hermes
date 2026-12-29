// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// bluetoothTimeout bounds the whole exchange with Home Assistant.
var bluetoothTimeout = 10 * time.Second

// errNoToken says that there is no usable access token to ask Home Assistant with.
var errNoToken = errors.New("no usable access token")

// askBluetooth asks the Home Assistant at target about its Bluetooth integration and says how long that took. On the target "supervisor" it goes
// through the Supervisor with the add-on's own token; else it signs in at the URL with the token file the ha-repairs task uses by default.
func askBluetooth(home string) func(context.Context, string) (hass.Bluetooth, time.Duration, error) {
	return func(ctx context.Context, target string) (hass.Bluetooth, time.Duration, error) {
		ctx, cancel := context.WithTimeout(ctx, bluetoothTimeout)
		defer cancel()
		var s *hass.Session
		start := time.Now()
		if target == manifest.TargetSupervisor {
			tok := os.Getenv("SUPERVISOR_TOKEN")
			if tok == "" {
				return hass.Bluetooth{}, 0, errNoToken
			}
			var err error
			if s, err = hass.ConnectSupervisor(ctx, tok); err != nil {
				return hass.Bluetooth{}, 0, err
			}
		} else {
			tok, err := hass.ReadToken(filepath.Join(home, manifest.DefaultHARepairsTokenFile))
			if err != nil {
				return hass.Bluetooth{}, 0, fmt.Errorf("%w: %v", errNoToken, err)
			}
			if s, err = hass.Connect(ctx, target, tok); err != nil {
				return hass.Bluetooth{}, 0, err
			}
		}
		defer s.Close()
		b, err := s.Bluetooth()
		return b, time.Since(start), err
	}
}

// checkBluetooth says how many of the Bluetooth devices Home Assistant hears are connected. It is down only when Home Assistant runs and has no
// working Bluetooth. When Home Assistant cannot be asked the line is "<id> unknown <why>": its own outage is reported elsewhere.
func checkBluetooth(ctx context.Context, env Env, s CheckSpec) string {
	b, took, err := env.Bluetooth(ctx, s.Target)
	switch {
	case errors.Is(err, errNoToken):
		return s.ID + " unknown no access token for Home Assistant"
	case errors.Is(err, hass.ErrAuth):
		return s.ID + " unknown Home Assistant refused the access token"
	case errors.Is(err, hass.ErrStarting):
		return s.ID + " unknown Home Assistant is starting"
	case err != nil:
		var ce *hass.CommandError
		if errors.As(err, &ce) {
			return s.ID + " unknown Home Assistant refused to say (" + ce.Code + ")"
		}
		return s.ID + " unknown Home Assistant is not answering"
	case !b.Loaded:
		return s.ID + " down Bluetooth is not set up in Home Assistant"
	case b.Scanners == 0:
		return s.ID + " down no Bluetooth adapter"
	case b.Scanning == 0:
		return s.ID + " down adapter is not scanning"
	}
	noun := "devices"
	if b.Visible == 1 {
		noun = "device"
	}
	return fmt.Sprintf("%s up %dms %d of %d %s connected", s.ID, ms(took), b.Connected, b.Visible, noun)
}
