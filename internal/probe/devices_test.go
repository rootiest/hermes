// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var fleetT0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// fleetRig is a fake house: a clock, the labels and the devices. Hermes's state is in a real database.
type fleetRig struct {
	t      *testing.T
	w      *DeviceWatch
	path   string
	start  time.Time
	now    time.Time
	labels map[string][]string
	sensor map[string][]string // labels on entities
	dev    map[string]*hass.FleetDevice
	err    error
	told   []string
	alerts []string
}

func newFleetRig(t *testing.T) *fleetRig {
	r := &fleetRig{t: t, path: filepath.Join(t.TempDir(), "state.db"), start: fleetT0.Add(-24 * time.Hour), now: fleetT0, labels: map[string][]string{}, dev: map[string]*hass.FleetDevice{}}
	r.restart()
	return r
}

// restart is a restart of Hermes: a new watch on the same database.
func (r *fleetRig) restart() {
	db, err := state.Open(r.path)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { db.Close() })
	r.w = &DeviceWatch{Store: db, Tell: func(title, body string) { r.told = append(r.told, title+": "+body) },
		Alert: func(title, body string, urgent bool) {
			if urgent {
				title = "URGENT " + title
			}
			r.alerts = append(r.alerts, title+": "+body)
		},
		Ask: func(context.Context, string) (hass.Fleet, time.Duration, error) {
			f := hass.Fleet{Start: r.start, Now: r.now}
			for l, ids := range r.labels {
				f.Labels = append(f.Labels, hass.FleetLabel{Label: l, Devices: ids})
			}
			for l, ids := range r.sensor {
				f.Labels = append(f.Labels, hass.FleetLabel{Label: l, Entities: ids})
			}
			for _, d := range r.dev {
				f.Devices = append(f.Devices, *d)
			}
			return f, 12 * time.Millisecond, r.err
		}}
}

func (r *fleetRig) add(label, name string, entities ...hass.FleetEntity) {
	if len(entities) == 0 {
		entities = []hass.FleetEntity{{ID: "sensor." + name, State: "1", Entry: "loaded", Integration: "mqtt"}}
	}
	r.labels[label] = append(r.labels[label], name)
	r.dev[name] = &hass.FleetDevice{ID: name, Name: name, Entities: entities}
	r.set(name, "1")
}

// set gives a device's first entity a state, reported now unless it is unavailable.
func (r *fleetRig) set(name, st string) {
	e := &r.dev[name].Entities[0]
	e.State = st
	e.Reported = float64(r.now.Unix())
}

func (r *fleetRig) after(d time.Duration) { r.now = r.now.Add(d) }

func (r *fleetRig) check(want string, notices ...string) {
	r.t.Helper()
	if got := r.w.Check(context.Background(), CheckSpec{ID: "x", Kind: "devices"}); got != "x "+want {
		r.t.Errorf("%s: got %q, want %q", r.now.Format("01-02 15:04"), got, "x "+want)
	}
	slices.Sort(notices)
	if got := r.w.Notices(context.Background()); !slices.Equal(got, notices) {
		r.t.Errorf("%s: notices %q, want %q", r.now.Format("01-02 15:04"), got, notices)
	}
}

func (r *fleetRig) events() []string {
	r.t.Helper()
	ev, err := r.w.Store.(*state.DB).DeviceEvents(context.Background(), 0)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, e := range ev {
		out = append(out, e.Name+" "+e.Event+" "+e.At.Format("01-02 15:04"))
	}
	slices.Reverse(out)
	return out
}

func TestDeviceOfflineAfterTheGrace(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWatch, "lamp")
	r.add(labelCritical, "leak")
	r.check("up 12ms 2 of 2 devices online")
	r.set("lamp", "unavailable")
	r.check("up 12ms 1 of 2 devices offline")
	r.after(29 * time.Minute)
	r.check("up 12ms 1 of 2 devices offline")
	r.restart() // the grace goes on over a restart of Hermes
	r.after(time.Minute)
	r.check("up 12ms 1 of 2 devices offline", "device lamp offline since 2026-12-01 00:00 UTC")
	r.set("leak", "unavailable")
	r.check("up 12ms 2 of 2 devices offline", "device lamp offline since 2026-12-01 00:00 UTC")
	r.after(30 * time.Minute)
	r.check("down 2 of 2 devices offline (1 critical)", "device lamp offline since 2026-12-01 00:00 UTC", "device leak offline since 2026-12-01 00:30 UTC")
	r.set("lamp", "1")
	r.set("leak", "1")
	r.check("up 12ms 2 of 2 devices online")
	if got, want := r.events(), []string{"lamp offline 12-01 00:00", "leak offline 12-01 00:30", "lamp online 12-01 01:00", "leak online 12-01 01:00"}; !sameSet(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if len(r.told) != 0 {
		t.Errorf("messages about devices that are watched, not awaited: %q", r.told)
	}
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func TestDeviceBlipLeavesNoTrace(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelCritical, "leak")
	for range 5 {
		r.set("leak", "1")
		r.check("up 12ms 1 of 1 device online")
		r.after(20 * time.Minute)
		r.set("leak", "unavailable")
		r.check("up 12ms 1 of 1 device offline")
		r.after(20 * time.Minute)
	}
	if ev := r.events(); len(ev) != 0 {
		t.Errorf("events of dropouts within the grace: %q", ev)
	}
}

func TestDeviceOfflineOverARestartOfHomeAssistant(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWatch, "lamp")
	r.labels["fleet_silent_6h"] = []string{"lamp"}
	r.check("up 12ms 1 of 1 device online")
	r.after(5 * time.Hour)
	r.start = r.now // a restart writes every entity anew, though the lamp said nothing
	r.set("lamp", "1")
	r.check("unknown Home Assistant has just started")
	r.after(deviceSettle)
	r.check("up 12ms 1 of 1 device online")
	r.after(time.Hour)
	r.check("up 12ms 1 of 1 device online", "device lamp silent since 2026-12-01 00:00 UTC")
	r.set("lamp", "2")
	r.check("up 12ms 1 of 1 device online")
	r.set("lamp", "unavailable")
	r.check("up 12ms 1 of 1 device offline")
	r.after(time.Hour)
	r.check("up 12ms 1 of 1 device offline", "device lamp offline since 2026-12-01 06:05 UTC")
	r.start = r.now
	r.after(time.Hour)
	r.restart()
	r.check("up 12ms 1 of 1 device offline", "device lamp offline since 2026-12-01 06:05 UTC")
}

func TestDeviceThatWakesUp(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWake, "tv")
	r.set("tv", "unavailable")
	r.check("up 12ms 0 of 0 devices online") // off is how it should be
	r.after(48 * time.Hour)
	r.check("up 12ms 0 of 0 devices online")
	r.set("tv", "idle")
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-03 00:00 UTC")
	r.restart()
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-03 00:00 UTC")
	r.set("tv", "unavailable")
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-03 00:00 UTC")
	r.after(10 * time.Minute) // it restarts for its update: one wake-up, not two
	r.set("tv", "idle")
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-03 00:00 UTC")
	r.set("tv", "unavailable")
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-03 00:00 UTC")
	r.after(time.Hour)
	r.check("up 12ms 0 of 0 devices online", "device tv was awake, off again since 2026-12-03 00:10 UTC")
	r.after(24 * time.Hour)
	r.check("up 12ms 0 of 0 devices online")
	if want := []string{"tv woke up: tv came online at 2026-12-03 00:00 UTC. It had been off since 2026-12-01 00:00 UTC."}; !slices.Equal(r.told, want) {
		t.Errorf("told %q, want %q", r.told, want)
	}
	if got, want := r.events(), []string{"tv online 12-03 00:00", "tv offline 12-03 00:10"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

func TestDeviceOnWhenFirstSeenIsNoWakeUp(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWake, "tv")
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-01 00:00 UTC")
	if len(r.told) != 0 {
		t.Errorf("told %q", r.told)
	}
}

func TestDeviceBatteries(t *testing.T) {
	battery := func(id, st string) hass.FleetEntity { return hass.FleetEntity{ID: id, State: st, Class: "battery"} }
	for want, es := range map[string][]hass.FleetEntity{
		"":                             {battery("sensor.b", "20"), battery("binary_sensor.b", "off")},
		" (19%)":                       {battery("sensor.b", "19.4")},
		" (it says so itself, at 57%)": {battery("sensor.b", "57"), battery("binary_sensor.b", "on")},
		" (it says so itself)":         {battery("binary_sensor.b", "on")},
		" (3%)":                        {battery("sensor.b", "3"), battery("sensor.c", "90"), battery("binary_sensor.b", "on")},
	} {
		if got := deviceBattery(hass.FleetDevice{Entities: es}); got != want {
			t.Errorf("%+v: %q, want %q", es, got, want)
		}
	}
	if got := deviceBattery(hass.FleetDevice{Entities: []hass.FleetEntity{battery("sensor.b", "unknown"), {ID: "sensor.t", State: "4"}}}); got != "" {
		t.Errorf("no level known: %q", got)
	}
	r := newFleetRig(t)
	r.add(labelWatch, "button", battery("sensor.b", ""))
	r.set("button", "12")
	r.check("up 12ms 1 of 1 device online", "device button has a low battery (12%)")
}

func TestDeviceHere(t *testing.T) {
	e := func(id, st string) hass.FleetEntity { return hass.FleetEntity{ID: id, State: st} }
	link := func(id, st string) hass.FleetEntity {
		return hass.FleetEntity{ID: id, State: st, Class: "connectivity"}
	}
	for name, c := range map[string]struct {
		es   []hass.FleetEntity
		want bool
	}{
		"one entity has a state":          {[]hass.FleetEntity{e("sensor.a", "unavailable"), e("sensor.b", "4")}, true},
		"none has":                        {[]hass.FleetEntity{e("sensor.a", "unavailable"), e("sensor.b", "unavailable")}, false},
		"nothing known yet":               {[]hass.FleetEntity{e("sensor.a", "unknown")}, true},
		"unknown beside unavailable":      {[]hass.FleetEntity{e("sensor.a", "unknown"), e("sensor.b", "unavailable")}, false},
		"an update entity does not count": {[]hass.FleetEntity{e("update.a", "off"), e("sensor.b", "unavailable")}, false},
		"buttons only, there":             {[]hass.FleetEntity{e("button.a", "unknown")}, true},
		"buttons only, gone":              {[]hass.FleetEntity{e("button.a", "unavailable")}, false},
		"unknown sensor, button gone":     {[]hass.FleetEntity{e("sensor.a", "unknown"), e("button.a", "unavailable")}, true},
		"disconnected, the rest gone":     {[]hass.FleetEntity{link("binary_sensor.a", "off"), e("sensor.b", "unavailable")}, false},
		"disconnected, nothing else":      {[]hass.FleetEntity{link("binary_sensor.a", "off")}, false},
		"disconnected, but it reports":    {[]hass.FleetEntity{link("binary_sensor.a", "off"), e("sensor.b", "4")}, true},
		"connected, the rest gone":        {[]hass.FleetEntity{link("binary_sensor.a", "on"), e("sensor.b", "unavailable")}, true},
		"another sensor that is off":      {[]hass.FleetEntity{e("binary_sensor.a", "off"), e("sensor.b", "unavailable")}, true},
		"a connectivity switch is off":    {[]hass.FleetEntity{link("switch.a", "off"), e("sensor.b", "unavailable")}, true},
	} {
		if got := deviceHere(hass.FleetDevice{Entities: c.es}); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestDeviceReportedLeavesOutALostConnection(t *testing.T) {
	d := hass.FleetDevice{Entities: []hass.FleetEntity{
		{ID: "sensor.a", State: "4", Reported: 1000},
		{ID: "binary_sensor.a", State: "off", Class: "connectivity", Reported: 2000},
	}}
	if got := deviceReported(d); !got.Equal(hass.Epoch(1000)) {
		t.Errorf("last report %v, want that of the sensor", got)
	}
}

func TestDevicesOfAFailedIntegrationAreOneNotice(t *testing.T) {
	r := newFleetRig(t)
	for _, n := range []string{"fridge", "dryer"} {
		r.add(labelWatch, n, hass.FleetEntity{ID: "sensor." + n, Integration: "smartthings", Entry: "setup_retry"})
		r.set(n, "unavailable")
	}
	r.check("up 12ms 2 of 2 devices offline")
	r.after(time.Hour)
	r.check("up 12ms 2 of 2 devices offline", "integration smartthings is not loaded (setup_retry), offline with it: dryer, fridge")
}

func TestDeviceLabelMistakes(t *testing.T) {
	r := newFleetRig(t)
	r.check("down no device has a fleet label in Home Assistant")
	r.labels[labelWatch] = nil
	r.check("down no device has a fleet label in Home Assistant", "label fleet_watch is on no device")
	r.add(labelWatch, "lamp")
	r.labels[labelCritical] = []string{"lamp"}
	r.labels["fleet_wach"] = []string{"lamp"}
	r.labels["fleet_silent_0h"] = []string{"lamp"}
	r.add(labelWake, "tv")
	r.labels["fleet_silent_2d"] = []string{"tv"}
	r.add(labelWatch, "empty")
	r.dev["empty"].Entities = nil
	r.check("up 12ms 1 of 1 device online",
		"device lamp has both labels fleet_critical and fleet_watch: fleet_critical counts",
		"label fleet_wach is not one Hermes knows", "label fleet_silent_0h is not one Hermes knows",
		"device tv has fleet_silent_2d but neither fleet_watch nor fleet_critical",
		"device tv awake since 2026-12-01 00:00 UTC", "device empty has no entities to judge it by")
}

func TestDeviceThatLosesItsLabelIsForgotten(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWatch, "lamp")
	r.add(labelWatch, "plug")
	r.check("up 12ms 2 of 2 devices online")
	r.labels[labelWatch] = []string{"plug"}
	delete(r.dev, "lamp")
	r.check("up 12ms 1 of 1 device online")
	if got, _ := r.w.Store.Devices(context.Background(), "x"); len(got) != 1 || got[0].ID != "plug" {
		t.Errorf("kept: %+v", got)
	}
}

func TestDevicesWhenHomeAssistantIsAway(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWatch, "lamp")
	r.set("lamp", "unavailable")
	r.check("up 12ms 1 of 1 device offline")
	r.after(time.Hour)
	r.check("up 12ms 1 of 1 device offline", "device lamp offline since 2026-12-01 00:00 UTC")
	r.err = errors.New("connection refused")
	r.check("unknown Home Assistant is not answering", "device lamp offline since 2026-12-01 00:00 UTC") // for five minutes
	r.w.at["x"] = time.Now().Add(-staleAfter - time.Second)
	r.check("unknown Home Assistant is not answering")
}

// failingStore refuses to save once.
type failingStore struct {
	DeviceStore
	fail bool
}

func (f *failingStore) AddDeviceEvent(ctx context.Context, e state.DeviceEvent) error {
	if f.fail {
		f.fail = false
		return errors.New("disk full")
	}
	return f.DeviceStore.AddDeviceEvent(ctx, e)
}

func (f *failingStore) SaveDevice(ctx context.Context, d state.Device, ev ...state.DeviceEvent) error {
	if f.fail {
		f.fail = false
		return errors.New("disk full")
	}
	return f.DeviceStore.SaveDevice(ctx, d, ev...)
}

func TestDeviceWakeUpThatCouldNotBeSavedIsToldOnce(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWake, "tv")
	r.set("tv", "unavailable")
	r.check("up 12ms 0 of 0 devices online")
	db := r.w.Store
	r.w.Store = &failingStore{db, true}
	r.after(time.Hour)
	r.set("tv", "on")
	r.check("up 12ms 0 of 0 devices online")
	r.after(time.Minute)
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-01 01:01 UTC")
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-01 01:01 UTC")
	if len(r.told) != 1 || !strings.HasPrefix(r.told[0], "tv woke up") {
		t.Errorf("told %q", r.told)
	}
}

func TestDeviceCount(t *testing.T) {
	for _, c := range []struct {
		total, offline, critical, planned int
		want                              string
	}{
		{7, 0, 0, 0, "7 of 7 devices online"},
		{1, 0, 0, 0, "1 of 1 device online"},
		{0, 0, 0, 0, "0 of 0 devices online"},
		{7, 1, 0, 0, "1 of 7 devices offline"},
		{7, 2, 0, 2, "2 of 7 devices offline (planned)"},
		{7, 2, 2, 0, "2 of 7 devices offline (critical)"},
		{7, 2, 0, 1, "2 of 7 devices offline (1 planned)"},
		{7, 3, 1, 1, "3 of 7 devices offline (1 critical, 1 planned)"},
	} {
		if got := deviceCount(c.total, c.offline, c.critical, c.planned); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}
