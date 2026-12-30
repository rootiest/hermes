// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func (r *fleetRig) window(w state.DeviceWindow) int64 {
	r.t.Helper()
	w.Check, w.Name, w.Opened = "x", w.Device, r.now
	if w.Starts.IsZero() {
		w.Starts = r.now
	}
	if w.Reason == "" {
		w.Reason = "maintenance"
	}
	id, err := r.w.Store.(*state.DB).AddDeviceWindow(context.Background(), w)
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

func TestTimedDeviceWindow(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelCritical, "leak")
	r.add(labelWatch, "lamp")
	r.check("up 12ms 2 of 2 devices online")
	r.window(state.DeviceWindow{Device: "leak", Covers: []string{"offline"}, Starts: r.now.Add(time.Hour), Ends: r.now.Add(5 * time.Hour), Notes: "new pump"})
	r.check("up 12ms 2 of 2 devices online") // it has not started
	r.after(time.Hour)
	r.set("leak", "unavailable")
	planned := "device leak planned: offline (maintenance), until 2026-12-01 05:00 UTC: new pump; it is critical and protects nothing meanwhile"
	r.check("up 12ms 1 of 2 devices online, 1 planned (1 critical)", planned)
	r.after(2 * time.Hour)
	r.restart()
	r.check("up 12ms 1 of 2 devices online, 1 planned (1 critical)", planned)
	r.after(2 * time.Hour) // over, and it is still away
	r.check("down 1 critical device offline, 1 of 2 devices online", "device leak offline since 2026-12-01 01:00 UTC")
	all, _ := r.w.Store.(*state.DB).DeviceWindows(context.Background())
	if len(all) != 1 || all[0].ClosedHow != state.WindowEnded || !all[0].Closed.Equal(all[0].Ends) {
		t.Errorf("history %+v", all)
	}
	if ev := r.events(); !slices.Equal(ev, []string{"leak offline 12-01 01:00"}) {
		t.Errorf("a planned outage is still in the history: %q", ev)
	}
}

// Each value holds its own signal and no other: a device with every problem at once, one value at a time.
func TestDeviceWindowCoversOnlyItsOwn(t *testing.T) {
	offline, silent, battery := "device bad offline since 2026-12-01 00:00 UTC", "device bad silent since 2026-12-01 00:00 UTC", "device bad has a low battery (5%)"
	for _, c := range []struct {
		covers     string
		away       string // the line and notices while it is unavailable
		awayNotice []string
		here       string // and while it is there, silent and low on battery
		hereNotice []string
	}{
		{"", "0 of 1 device online", []string{offline}, "1 of 1 device online", []string{silent, battery}},
		{"offline", "0 of 1 device online, 1 planned", nil, "1 of 1 device online", []string{battery}},
		{"bad-data", "0 of 1 device online", []string{offline}, "0 of 1 device online, 1 planned", nil},
		{"false-online", "0 of 1 device online", []string{offline}, "0 of 1 device online, 1 planned", []string{silent, battery}},
		{"low-battery", "0 of 1 device online", []string{offline}, "1 of 1 device online", []string{silent}},
		{"nonsense", "0 of 1 device online", []string{offline}, "1 of 1 device online", []string{silent, battery}},
	} {
		for _, away := range []bool{true, false} {
			r := newFleetRig(t)
			r.add(labelWatch, "bad", hass.FleetEntity{ID: "sensor.b", Class: "battery"})
			r.labels["fleet_silent_1h"] = []string{"bad"}
			r.set("bad", "5")
			r.w.Check(context.Background(), CheckSpec{ID: "x"})
			want, notices := c.here, c.hereNotice
			if away {
				r.set("bad", "unavailable")
				want, notices = c.away, c.awayNotice
			}
			if c.covers != "" {
				r.window(state.DeviceWindow{Device: "bad", Covers: []string{c.covers}})
				notices = append(slices.Clone(notices), "device bad planned: "+c.covers+" (maintenance), open-ended")
			}
			r.w.Check(context.Background(), CheckSpec{ID: "x"})
			r.after(2 * time.Hour)
			t.Logf("covers %q, away %v", c.covers, away)
			r.check("up 12ms "+want, notices...)
		}
	}
}

func TestEveryCoverHoldsASignal(t *testing.T) {
	var all signal
	for _, c := range WindowCovers {
		if c.holds == 0 || all.has(c.holds) {
			t.Errorf("%s holds nothing, or what another one holds", c.Name)
		}
		all |= c.holds
	}
	doc, err := os.ReadFile("../../docs/devices.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range WindowCovers {
		if !strings.Contains(string(doc), "| `"+c.Name+"` |") {
			t.Errorf("docs/devices.md does not list the cover %s", c.Name)
		}
	}
	for _, c := range WindowReasons {
		if !strings.Contains(string(doc), "| `"+c.Name+"` |") {
			t.Errorf("docs/devices.md does not list the reason %s", c.Name)
		}
	}
}

func TestDeviceWindowUntilBack(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWatch, "leak")
	r.window(state.DeviceWindow{Device: "leak", Covers: []string{"offline"}, UntilBack: true})
	note := "device leak planned: offline (maintenance), until it is back"
	for range 3 { // still there: it has yet to be taken away
		r.check("up 12ms 1 of 1 device online", note)
		r.after(time.Hour)
	}
	r.set("leak", "unavailable")
	r.check("up 12ms 0 of 1 device online, 1 planned", note)
	r.after(72 * time.Hour)
	r.set("leak", "1")
	r.check("up 12ms 1 of 1 device online", note)
	r.after(20 * time.Minute)
	r.set("leak", "unavailable") // not steady yet
	r.check("up 12ms 0 of 1 device online, 1 planned", note)
	r.after(20 * time.Minute)
	r.set("leak", "1")
	r.check("up 12ms 1 of 1 device online", note)
	r.restart()
	r.after(29 * time.Minute)
	r.check("up 12ms 1 of 1 device online", note)
	if len(r.told) != 0 {
		t.Errorf("told too early: %q", r.told)
	}
	r.after(time.Minute)
	r.check("up 12ms 1 of 1 device online", note)
	r.after(time.Minute)
	r.check("up 12ms 1 of 1 device online")
	if len(r.told) != 1 || !strings.HasPrefix(r.told[0], "leak is back: leak has been online since 2026-12-04 03:40 UTC") {
		t.Errorf("told %q", r.told)
	}
	r.set("leak", "unavailable")
	r.check("up 12ms 0 of 1 device online")
	r.after(time.Hour)
	r.check("up 12ms 0 of 1 device online", "device leak offline since 2026-12-04 04:11 UTC")
}

func TestOpenEndedDeviceWindowIsBroughtToMind(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWatch, "lamp")
	r.window(state.DeviceWindow{Device: "lamp", Covers: []string{"low-battery"}, Reason: "battery"})
	r.window(state.DeviceWindow{Device: "lamp", Covers: []string{"bad-data"}, Ends: r.now.Add(60 * 24 * time.Hour)}) // timed: none
	for day := range 22 {
		if day%5 == 0 {
			r.restart()
		}
		r.w.Check(context.Background(), CheckSpec{ID: "x"})
		r.w.Check(context.Background(), CheckSpec{ID: "x"})
		if want := day / 7; len(r.told) != want {
			t.Fatalf("day %d: %d reminders, want %d: %q", day, len(r.told), want, r.told)
		}
		r.after(24 * time.Hour)
	}
	if !strings.Contains(r.told[0], "hermes devices close 1") || !strings.Contains(r.told[0], "low-battery (battery), open-ended") {
		t.Errorf("the reminder: %q", r.told[0])
	}
}

func TestDeviceWindowOnAWakeDevice(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWake, "tv")
	r.set("tv", "unavailable")
	r.check("up 12ms 0 of 0 devices online")
	id := r.window(state.DeviceWindow{Device: "tv", Covers: []string{"false-online"}})
	r.after(time.Hour)
	r.set("tv", "on")
	r.check("up 12ms 0 of 0 devices online", "device tv planned: false-online (maintenance), open-ended")
	if len(r.told) != 0 || len(r.events()) != 0 {
		t.Errorf("a wake-up that is not believed: %q %q", r.told, r.events())
	}
	r.w.Store.CloseDeviceWindow(context.Background(), id, r.now, state.WindowClosedByHand)
	r.check("up 12ms 0 of 0 devices online", "device tv awake since 2026-12-01 01:00 UTC")
	if len(r.told) != 1 {
		t.Errorf("told %q", r.told)
	}
}

func TestDeviceWindowOfADeviceWithoutALabel(t *testing.T) {
	r := newFleetRig(t)
	r.add(labelWatch, "lamp")
	r.window(state.DeviceWindow{Device: "gone", Covers: []string{"offline"}})
	r.check("up 12ms 1 of 1 device online", "device gone planned: offline (maintenance), open-ended; it has no fleet label, so the window does nothing")
}
