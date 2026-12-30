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

// homeTimeout bounds the whole exchange with Home Assistant.
var homeTimeout = 10 * time.Second

// errNoToken says that there is no usable access token to ask Home Assistant with.
var errNoToken = errors.New("no usable access token")

// homeSession signs in to the Home Assistant at target. On the target "supervisor" it goes through the Supervisor with the add-on's own token; else it
// signs in at the URL with the token file the ha-repairs task uses by default.
func homeSession(ctx context.Context, home, target string) (*hass.Session, error) {
	if target == manifest.TargetSupervisor {
		tok := os.Getenv("SUPERVISOR_TOKEN")
		if tok == "" {
			return nil, errNoToken
		}
		return hass.ConnectSupervisor(ctx, tok)
	}
	tok, err := hass.ReadToken(filepath.Join(home, manifest.DefaultHARepairsTokenFile))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errNoToken, err)
	}
	return hass.Connect(ctx, target, tok)
}

// askHome asks the Home Assistant at target one thing and says how long that took, signing in included.
func askHome[T any](home string, ask func(*hass.Session) (T, error)) func(context.Context, string) (T, time.Duration, error) {
	return func(ctx context.Context, target string) (T, time.Duration, error) {
		ctx, cancel := context.WithTimeout(ctx, homeTimeout)
		defer cancel()
		start := time.Now()
		s, err := homeSession(ctx, home, target)
		if err != nil {
			var none T
			return none, 0, err
		}
		defer s.Close()
		v, err := ask(s)
		return v, time.Since(start), err
	}
}

// homeUnknown is why Home Assistant could not be asked, for an "<id> unknown <why>" line: its own outage is reported elsewhere.
func homeUnknown(err error) string {
	var ce *hass.CommandError
	switch {
	case errors.Is(err, errNoToken):
		return "no access token for Home Assistant"
	case errors.Is(err, hass.ErrAuth):
		return "Home Assistant refused the access token"
	case errors.Is(err, hass.ErrStarting):
		return "Home Assistant is starting"
	case errors.As(err, &ce):
		return "Home Assistant refused to say (" + ce.Code + ")"
	}
	return "Home Assistant is not answering"
}

// checkBluetooth says how many of the Bluetooth devices Home Assistant hears are connected. It is down only when Home Assistant runs and has no
// working Bluetooth. When Home Assistant cannot be asked the line is "<id> unknown <why>": its own outage is reported elsewhere.
func checkBluetooth(ctx context.Context, env Env, s CheckSpec) string {
	b, took, err := env.Bluetooth(ctx, s.Target)
	switch {
	case err != nil:
		return s.ID + " unknown " + homeUnknown(err)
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
