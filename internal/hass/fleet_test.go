// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hass_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/hass/hasstest"
)

func fleetOf(t *testing.T, set func(*hasstest.Server)) (hass.Fleet, error) {
	t.Helper()
	srv := hasstest.New("tok")
	t.Cleanup(srv.Close)
	set(srv)
	s, err := hass.Connect(context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	return s.Fleet()
}

func TestFleet(t *testing.T) {
	answer := map[string]any{"start": 1000.5, "now": 5000.25,
		"labels":  []any{map[string]any{"label": "fleet_watch", "devices": []string{"d1"}}},
		"devices": []any{map[string]any{"id": "d1", "name": "Lamp", "entities": []any{map[string]any{"id": "light.lamp", "state": "on", "reported": 4000.5, "class": "", "integration": "matter", "entry": "loaded"}}}}}
	text, _ := json.Marshal(answer)
	for name, tpl := range map[string]any{"as an object": answer, "as text": string(text)} {
		f, err := fleetOf(t, func(s *hasstest.Server) { s.Template = tpl })
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if f.Now.Unix() != 5000 || f.Start.Unix() != 1000 || len(f.Labels) != 1 || f.Labels[0].Devices[0] != "d1" || len(f.Devices) != 1 || f.Devices[0].Entities[0].Integration != "matter" {
			t.Errorf("%s: %+v", name, f)
		}
	}
}

func TestFleetThatCannotBeRead(t *testing.T) {
	if _, err := fleetOf(t, func(s *hasstest.Server) { s.State = "STARTING" }); !errors.Is(err, hass.ErrStarting) {
		t.Errorf("starting: %v", err)
	}
	var ce *hass.CommandError
	if _, err := fleetOf(t, func(s *hasstest.Server) { s.TemplateError = "UndefinedError" }); !errors.As(err, &ce) || ce.Code != "template_error" {
		t.Errorf("a template that fails: %v", err)
	}
	if _, err := fleetOf(t, func(s *hasstest.Server) { s.Template = map[string]any{} }); err == nil {
		t.Error("an answer without times is taken for an empty fleet")
	}
}
