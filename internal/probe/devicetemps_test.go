// Copyright (C) 2027 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func temp(id, name, unit string) hass.FleetEntity {
	return hass.FleetEntity{ID: id, Name: name, Class: "temperature", Unit: unit, Entry: "loaded"}
}

func TestImpossibleTemperatures(t *testing.T) {
	for _, c := range []struct {
		state, unit string
		indoor, bad bool
	}{
		{"-2", "°F", false, false}, // a freezer
		{"85", "°C", false, false}, // a chip
		{"85", "°C", true, true},
		{"-196.6", "°F", false, true},
		{"-40", "°C", false, true},
		{"-40", "°F", false, true},
		{"0", "K", false, true},
		{"293", "K", true, false},
		{"327.67", "°C", false, true},
		{"nan", "°C", false, true},
		{"inf", "°C", true, true},
		{"-10", "°C", true, false}, // a house without heating
		{"-25", "°C", true, true},
		{"unavailable", "°C", true, false},
		{"unknown", "°C", true, false},
		{"-500", "", false, false}, // not a unit of temperature
	} {
		v, ok := readTemp(hass.FleetEntity{State: c.state, Unit: c.unit})
		if got := ok && impossible(v, c.indoor); got != c.bad {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestLimitLabels(t *testing.T) {
	for label, want := range map[string]struct {
		side string
		c    float64
	}{
		"fleet_high_50f":      {state.TempHigh, 10},
		"fleet_low_10c":       {state.TempLow, 10},
		"fleet_low_minus_40f": {state.TempLow, -40},
		"fleet_low_0c":        {state.TempLow, 0},
		"fleet_low_10":        {},
		"fleet_low_10k":       {},
		"fleet_low":           {},
		"fleet_high_1000f":    {},
	} {
		side, c, ok := limitOf(label)
		if side != want.side || math.Abs(c-want.c) > 1e-9 || ok != (want.side != "") {
			t.Errorf("%s: %q %v %v", label, side, c, ok)
		}
	}
}

// tempRig is a house with a hall at 66 °F.
func tempRig(t *testing.T) *fleetRig {
	r := newFleetRig(t)
	r.add(labelWatch, "hall", temp("sensor.hall", "Hall temperature", "°F"))
	r.sensor = map[string][]string{labelIndoor: {"sensor.hall"}}
	r.set("hall", "66")
	r.check(inRange)
	return r
}

const (
	allOn   = "up 12ms 1 of 1 device online"
	inRange = allOn + "; 1 of 1 temperature in range"
	bothIn  = allOn + "; 2 of 2 temperatures in range"
	unknown = allOn + "; 0 of 1 temperature in range (1 unknown)"
	tooCold = allOn + "; 1 of 1 temperature out of range; Hall temperature too low"
)

func (r *fleetRig) run() { r.w.Check(context.Background(), CheckSpec{ID: "x", Kind: "devices"}) }

func (r *fleetRig) messages(alerts, told []string) {
	r.t.Helper()
	if !slices.Equal(r.alerts, alerts) || !slices.Equal(r.told, told) {
		r.t.Errorf("alerts %q, told %q; want %q, %q", r.alerts, r.told, alerts, told)
	}
}

func TestRoomThatTurnsCold(t *testing.T) {
	r := tempRig(t)
	r.set("hall", "49.9")
	r.check(inRange)
	r.after(9 * time.Minute)
	r.check(inRange)
	r.set("hall", "50") // a window was open
	r.check(inRange)
	r.set("hall", "48")
	r.after(time.Minute)
	r.check(inRange)
	r.after(tempGrace)
	r.check(tooCold+": 48 °F", "Hall temperature too cold since 2026-12-01 00:10 UTC (48 °F)")
	r.restart() // one message, over a restart too
	r.set("hall", "50.5")
	r.check(tooCold+": 50.5 °F", "Hall temperature too cold since 2026-12-01 00:10 UTC (50.5 °F)")
	r.set("hall", "-196.6") // a fault is not the end of it
	r.check(allOn+"; 1 of 1 temperature out of range; Hall temperature impossible: -196.6 °F; Hall temperature too low", "Hall temperature too cold since 2026-12-01 00:10 UTC", "device hall reports an impossible temperature (sensor.hall: -196.6 °F)")
	r.after(time.Hour)
	r.set("hall", "51")
	r.check(inRange)
	r.restart()
	r.check(inRange)
	r.messages([]string{"URGENT Hall temperature is too cold: Hall temperature is 48 °F and has been under 50 °F since 2026-12-01 00:10 UTC. Check the heating: pipes can freeze."},
		[]string{"Hall temperature is right again: Hall temperature is 51 °F. It had been too cold since 2026-12-01 00:10 UTC."})
	if got, want := r.events(), []string{"Hall temperature too-low 12-01 00:10", "Hall temperature right 12-01 01:20"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

func TestRefrigerator(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWatch, "fridge", temp("sensor.fridge", "Fridge", "°F"), temp("sensor.freezer", "Freezer", "°F"), temp("number.fridge", "Fridge target", "°F"))
	r.sensor = map[string][]string{"fleet_low_33f": {"sensor.fridge"}, "fleet_high_40f": {"sensor.fridge"}, "fleet_high_10f": {"sensor.freezer"}}
	set := func(fridge, freezer string) {
		r.set("fridge", fridge)
		r.dev["fridge"].Entities[1].State = freezer
	}
	set("35", "-2")
	r.check(bothIn)
	set("46", "5") // the door is open
	r.check(bothIn)
	r.after(5 * time.Minute)
	set("40", "10")
	r.check(bothIn)
	set("41", "12")
	r.check(bothIn)
	r.after(tempGrace)
	r.check(allOn+"; 2 of 2 temperatures out of range; Freezer too high: 12 °F; Fridge too high: 41 °F", "Fridge too warm since 2026-12-01 00:05 UTC (41 °F)", "Freezer too warm since 2026-12-01 00:05 UTC (12 °F)")
	set("31", "-2") // repaired, and set too cold: one ends, then the other begins
	r.check(bothIn)
	r.check(bothIn)
	r.after(tempGrace)
	r.check(allOn+"; 1 of 2 temperatures out of range; Fridge too low: 31 °F", "Fridge too cold since 2026-12-01 00:15 UTC (31 °F)")
	r.messages([]string{"Fridge is too warm: Fridge is 41 °F and has been over 40 °F since 2026-12-01 00:05 UTC.",
		"Freezer is too warm: Freezer is 12 °F and has been over 10 °F since 2026-12-01 00:05 UTC.",
		"Fridge is too cold: Fridge is 31 °F and has been under 33 °F since 2026-12-01 00:15 UTC."},
		[]string{"Fridge is right again: Fridge is 31 °F. It had been too warm since 2026-12-01 00:05 UTC.",
			"Freezer is right again: Freezer is -2 °F. It had been too warm since 2026-12-01 00:05 UTC."})
}

func TestImpossibleTemperatureIsNotCold(t *testing.T) {
	r := tempRig(t)
	r.set("hall", "-196.6")
	bad := "device hall reports an impossible temperature (sensor.hall: -196.6 °F)"
	r.check(unknown+"; Hall temperature impossible: -196.6 °F", bad)
	r.after(time.Hour)
	r.check(unknown+"; Hall temperature impossible: -196.6 °F", bad)
	r.messages(nil, nil)
}

func TestTemperatureThatCouldNotBeSavedIsToldOnce(t *testing.T) {
	r := tempRig(t)
	r.set("hall", "40")
	r.check(inRange)
	r.after(tempGrace)
	r.w.Store = &failingStore{r.w.Store, true}
	r.check(inRange)
	r.after(time.Minute)
	line := "Hall temperature too cold since 2026-12-01 00:00 UTC (40 °F)"
	r.check(tooCold+": 40 °F", line)
	r.check(tooCold+": 40 °F", line)
	if len(r.alerts) != 1 {
		t.Errorf("alerts %q", r.alerts)
	}
}

func TestTemperatureUnderAWindow(t *testing.T) {
	for _, covers := range []string{"temperature", "bad-data", "false-online"} {
		r := tempRig(t)
		if _, err := r.w.Store.(*state.DB).AddDeviceWindow(context.Background(), state.DeviceWindow{Check: "x", Device: "hall", Name: "hall", Starts: r.now, Ends: r.now.Add(time.Hour), Covers: []string{covers}, Reason: "other", Notes: "n", Opened: r.now}); err != nil {
			t.Fatal(err)
		}
		r.set("hall", "40")
		for range 3 {
			r.after(15 * time.Minute)
			r.run()
		}
		if len(r.alerts) != 0 {
			t.Errorf("%s: alerts under the window: %q", covers, r.alerts)
		}
		if line := r.w.Check(context.Background(), CheckSpec{ID: "x", Kind: "devices"}); !strings.HasSuffix(line, "; 0 of 1 temperature in range (1 unknown)") {
			t.Errorf("%s: %q", covers, line)
		}
		r.after(15 * time.Minute)
		r.check(inRange)
		r.after(tempGrace)
		r.check(tooCold+": 40 °F", "Hall temperature too cold since 2026-12-01 01:00 UTC (40 °F)")
		if len(r.alerts) != 1 {
			t.Errorf("%s: alerts after the window: %q", covers, r.alerts)
		}
	}
}

func TestTemperatureEndsWithTheLabel(t *testing.T) {
	for name, drop := range map[string]func(*fleetRig){
		"of the sensor": func(r *fleetRig) { r.sensor = nil },
		"of the device": func(r *fleetRig) { r.sensor = nil; r.labels[labelWatch] = []string{"lamp"} },
	} {
		r := tempRig(t)
		r.add(labelWatch, "lamp")
		r.set("hall", "40")
		r.run()
		r.after(tempGrace)
		r.run()
		drop(r)
		r.run()
		if wrong, err := r.w.Store.WrongTemps(context.Background(), "x"); err != nil || len(wrong) != 0 {
			t.Errorf("%s: still wrong: %v, %v", name, wrong, err)
		}
		if len(r.alerts) != 1 || len(r.told) != 0 {
			t.Errorf("%s: alerts %q, told %q", name, r.alerts, r.told)
		}
	}
}

func TestSensorLabelMistakes(t *testing.T) {
	r := tempRig(t)
	r.sensor = map[string][]string{labelIndoor: {}}
	r.check(allOn, "label fleet_indoor is on no sensor")
	r.sensor = map[string][]string{"fleet_low_50f": {"sensor.hall", "sensor.elsewhere"}, "fleet_high_40f": {"sensor.hall"}}
	r.labels["fleet_high_90f"] = []string{"hall"}
	r.check(allOn, "device hall has fleet_high_90f, which belongs on its temperature sensor",
		"sensor.elsewhere has fleet_low_50f but is no temperature sensor of a device with fleet_watch or fleet_critical",
		"sensor.hall has a low limit that is not under its high one: neither counts")
}

func TestRoomWithALimitOfItsOwn(t *testing.T) {
	r := tempRig(t)
	r.sensor["fleet_low_45f"] = []string{"sensor.hall"} // replaces the room's, though it is lower
	r.sensor["fleet_low_40f"] = []string{"sensor.hall"}
	r.set("hall", "47")
	r.check(inRange)
	r.after(time.Hour)
	r.check(inRange)
	r.set("hall", "44")
	r.check(inRange)
	r.after(time.Hour)
	r.check(tooCold+": 44 °F", "Hall temperature too cold since 2026-12-01 01:00 UTC (44 °F)")
}
