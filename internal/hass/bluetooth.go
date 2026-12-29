// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
)

// supervisorURL is where Home Assistant's API answers inside an add-on that asks for homeassistant_api.
const supervisorURL = "http://supervisor/core/websocket"

// ErrStarting is returned while Home Assistant answers but is not running yet (or is stopping), so what it lacks says nothing.
var ErrStarting = errors.New("home assistant is not running yet")

// ConnectSupervisor opens a session from inside an add-on, through the Supervisor. token is the add-on's own (SUPERVISOR_TOKEN).
func ConnectSupervisor(ctx context.Context, token string) (*Session, error) {
	u, err := url.Parse(supervisorURL)
	if err != nil {
		return nil, err
	}
	return connect(ctx, u, token)
}

// Bluetooth is what Home Assistant's Bluetooth integration sees: counts only, never a device's name or address.
type Bluetooth struct {
	Loaded    bool // the integration is set up
	Scanners  int  // adapters (and Bluetooth proxies) it uses
	Scanning  int  // those that are scanning now
	Visible   int  // devices heard lately, and the connected ones
	Connected int  // devices connected through Home Assistant
}

// Bluetooth asks for the state of the Bluetooth integration. Its commands are subscriptions: Home Assistant answers each and sends the present state
// as events right behind the answer, before it answers anything later, so a ping after them says that all of it has arrived. Closing the session
// ends the subscriptions. The commands need an administrator.
func (s *Session) Bluetooth() (Bluetooth, error) {
	var b Bluetooth
	raw, err := s.call("get_config", nil)
	if err != nil {
		return b, err
	}
	var cfg struct {
		State      string   `json:"state"`
		Components []string `json:"components"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return b, fmt.Errorf("get_config: %w", err)
	}
	if cfg.State != "RUNNING" {
		return b, ErrStarting
	}
	if !slices.Contains(cfg.Components, "bluetooth") {
		return b, nil
	}
	b.Loaded = true

	s.events = map[int][]json.RawMessage{}
	defer func() { s.events = nil }()
	subscribe := func(what string) (int, error) {
		_, err := s.call("bluetooth/subscribe_"+what, nil)
		return s.id, err
	}
	states, err := subscribe("scanner_state")
	if err != nil {
		return b, err
	}
	allocations, err := subscribe("connection_allocations")
	if err != nil {
		return b, err
	}
	adverts, err := subscribe("advertisements")
	if err != nil {
		return b, err
	}
	if _, err := s.call("ping", nil); err != nil {
		return b, err
	}

	scanning := map[string]bool{} // by scanner; the latest event is its state now
	for _, ev := range s.events[states] {
		var e struct {
			Source string  `json:"source"`
			Mode   *string `json:"current_mode"`
		}
		if err := json.Unmarshal(ev, &e); err != nil {
			return b, fmt.Errorf("scanner state: %w", err)
		}
		scanning[e.Source] = e.Mode != nil
	}
	b.Scanners = len(scanning)
	for _, on := range scanning {
		if on {
			b.Scanning++
		}
	}
	bySource := map[string][]string{}
	for _, ev := range s.events[allocations] {
		var list []struct {
			Source    string   `json:"source"`
			Allocated []string `json:"allocated"`
		}
		if err := json.Unmarshal(ev, &list); err != nil {
			return b, fmt.Errorf("connections: %w", err)
		}
		for _, a := range list {
			bySource[a.Source] = a.Allocated
		}
	}
	type device struct {
		Address string `json:"address"`
	}
	visible, connected := map[string]bool{}, map[string]bool{}
	for _, ev := range s.events[adverts] {
		var e struct {
			Add    []device `json:"add"`
			Remove []device `json:"remove"`
		}
		if err := json.Unmarshal(ev, &e); err != nil {
			return b, fmt.Errorf("advertisements: %w", err)
		}
		for _, d := range e.Add {
			visible[d.Address] = true
		}
		for _, d := range e.Remove {
			delete(visible, d.Address)
		}
	}
	for _, list := range bySource {
		for _, a := range list {
			connected[a], visible[a] = true, true // a connected device may stop advertising
		}
	}
	b.Visible, b.Connected = len(visible), len(connected)
	return b, nil
}
