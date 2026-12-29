// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hass_test

import (
	"context"
	"errors"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/hass/hasstest"
)

func TestBluetoothCounts(t *testing.T) {
	for name, c := range map[string]struct {
		fake *hasstest.Bluetooth
		want hass.Bluetooth
	}{
		"not set up":   {nil, hass.Bluetooth{}},
		"no adapter":   {&hasstest.Bluetooth{}, hass.Bluetooth{Loaded: true}},
		"not scanning": {&hasstest.Bluetooth{Modes: map[string]string{"hci0": ""}}, hass.Bluetooth{Loaded: true, Scanners: 1}},
		"nothing connected, one repeated, one gone": {&hasstest.Bluetooth{Modes: map[string]string{"hci0": "passive"}, Visible: []string{"A", "B", "B", "C"}, Gone: []string{"C"}},
			hass.Bluetooth{Loaded: true, Scanners: 1, Scanning: 1, Visible: 2}},
		"a connected device that stopped advertising": {&hasstest.Bluetooth{Modes: map[string]string{"hci0": "active", "proxy": ""}, Visible: []string{"A", "B"}, Connected: []string{"B", "D"}},
			hass.Bluetooth{Loaded: true, Scanners: 2, Scanning: 1, Visible: 3, Connected: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			srv := hasstest.New("tok")
			defer srv.Close()
			srv.Bluetooth = c.fake
			s, err := hass.Connect(context.Background(), srv.URL, "tok")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if got, err := s.Bluetooth(); err != nil || got != c.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, c.want)
			}
		})
	}
}

func TestBluetoothWhileStarting(t *testing.T) {
	srv := hasstest.New("tok")
	defer srv.Close()
	srv.State = "STARTING"
	s, err := hass.Connect(context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Bluetooth(); !errors.Is(err, hass.ErrStarting) {
		t.Fatalf("err = %v, want ErrStarting", err)
	}
}
