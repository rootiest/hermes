// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const (
	// deviceGrace is how long a device must be unavailable before it counts as offline.
	deviceGrace = 30 * time.Minute
	// deviceSettle is how long after a start of Home Assistant nothing is judged: its integrations are still reconnecting. A report from that time
	// says nothing either, since every entity is then written anew.
	deviceSettle = 5 * time.Minute
	// deviceLowBattery is the battery percentage under which a device's battery is low.
	deviceLowBattery = 20
	// deviceSeenEvery is how much newer a device's last report must be before it alone is worth a write to the database.
	deviceSeenEvery = 10 * time.Minute
	// deviceWokeFor is how long a notice about a wake-up stays after the device went off again.
	deviceWokeFor = 24 * time.Hour
)

// The labels that say how a device is watched (docs/devices.md), as Home Assistant's label ids, the most important first.
const (
	labelCritical = "fleet_critical"
	labelWatch    = "fleet_watch"
	labelWake     = "fleet_wake"
)

var deviceRoles = []string{labelCritical, labelWatch, labelWake}

// labelSilent is the label with a limit on a device's silence: fleet_silent_6h, fleet_silent_2d.
var labelSilent = regexp.MustCompile(`^fleet_silent_([1-9][0-9]{0,2})([hd])$`)

// passiveDomains are the entities that say nothing about whether a device is there: they have no state of their own, or keep one while it is away.
var passiveDomains = []string{"button", "event", "image", "notify", "scene", "stt", "tts", "update"}

// DeviceStore keeps what is known of the devices (*state.DB).
type DeviceStore interface {
	Devices(ctx context.Context, check string) ([]state.Device, error)
	SaveDevice(ctx context.Context, d state.Device, events ...state.DeviceEvent) error
	AddDeviceEvent(ctx context.Context, e state.DeviceEvent) error
	WrongTemps(ctx context.Context, check string) ([]state.DeviceEvent, error)
	ForgetDevice(ctx context.Context, check, id string) error
	OpenDeviceWindows(ctx context.Context, check string) ([]state.DeviceWindow, error)
	CloseDeviceWindow(ctx context.Context, id int64, at time.Time, how string) (bool, error)
	TrackDeviceWindow(ctx context.Context, w state.DeviceWindow) error
}

// DeviceWatch is the devices check: it asks Home Assistant for the labelled devices and compares them with what it knew. Set Store and Tell before the
// first check.
type DeviceWatch struct {
	Ask   func(ctx context.Context, target string) (hass.Fleet, time.Duration, error)
	Store DeviceStore              // nil: nothing is remembered across a restart of Hermes
	Tell  func(title, body string) // sends a message: a device woke up, a window closed by itself or is still open; nil: none is sent

	Alert func(title, body string, urgent bool) // sends a warning: a temperature is past its limit; urgent: a house is freezing; nil: none is sent

	known map[string]map[string]state.Device // by check, then by device
	temps map[string]map[string]sensorTemp   // the sensors past a limit, by check, then by entity

	mu      sync.Mutex
	notices map[string][]string
	at      map[string]time.Time
}

// NewDeviceWatch asks with the Home Assistant token kept under home.
func NewDeviceWatch(home string) *DeviceWatch {
	return &DeviceWatch{Ask: askHome(home, (*hass.Session).Fleet)}
}

// Notices are the lines for /notices of the last checks, none from a check that has had no answer for five minutes.
func (w *DeviceWatch) Notices(context.Context) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for id, lines := range w.notices {
		if time.Since(w.at[id]) <= staleAfter {
			out = append(out, lines...)
		}
	}
	slices.Sort(out)
	return out
}

// Check runs a devices check. The line has counts, and names only the sensors whose temperature is wrong; the other names are in the notices.
func (w *DeviceWatch) Check(ctx context.Context, s CheckSpec) string {
	f, took, err := w.Ask(ctx, s.Target)
	if err != nil {
		return s.ID + " unknown " + homeUnknown(err)
	}
	if f.Now.Sub(f.Start) < deviceSettle {
		return s.ID + " unknown Home Assistant has just started"
	}
	known, err := w.load(ctx, s.ID)
	if err != nil {
		log.Printf("%s: %v", s.ID, err)
		return s.ID + " unknown the state database cannot be read"
	}
	roles, limits, notices := deviceLabels(f)
	tempLimits, misplaced := sensorLimits(f, roles)
	notices = append(notices, misplaced...)
	windows, err := w.windows(ctx, s.ID, f.Now)
	if err != nil {
		log.Printf("%s: %v", s.ID, err)
		return s.ID + " unknown the state database cannot be read"
	}
	var total, online, critical, planned int
	var temps tempTally
	failed := map[string][]string{} // devices offline because their integration is not loaded, by integration
	for _, d := range f.Devices {
		role := roles[d.ID]
		if role == "" {
			continue
		}
		name := deviceName(d)
		if len(d.Entities) == 0 {
			notices = append(notices, "device "+name+" has no entities to judge it by")
			continue
		}
		here := deviceHere(d)
		covered := w.coverage(ctx, windows[d.ID], here, f.Now)
		v := w.update(ctx, s.ID, d.ID, name, role, here, covered, deviceReported(d), f, known)
		if role == labelWake {
			if n := wakeNotice(v, name, f.Now); n != "" && !covered.has(signalOffline) && !(here && covered.has(signalOnline)) {
				notices = append(notices, n)
			}
			continue
		}
		total++
		expected := !here && covered.has(signalOffline) || here && covered.has(signalOnline) // it counts as offline, and a window says so
		switch {
		case expected:
			planned++
		case here:
			online++
		}
		if !v.Online {
			if covered.has(signalOffline) {
				continue
			}
			if role == labelCritical {
				critical++
				if expected { // it was lost before it only seemed to be back: the worse of the two is told
					planned--
				}
			}
			if in := failedIntegration(d); in != "" {
				failed[in] = append(failed[in], name)
			} else {
				notices = append(notices, "device "+name+" offline since "+stamp(v.Since))
			}
			continue
		}
		if !here {
			continue
		}
		if limit := limits[d.ID]; limit > 0 && !covered.has(signalOffline|signalReadings) && !v.Seen.IsZero() && f.Now.Sub(v.Seen) > limit {
			notices = append(notices, "device "+name+" silent since "+stamp(v.Seen))
		}
		if b := deviceBattery(d); b != "" && !covered.has(signalBattery|signalReadings) {
			notices = append(notices, "device "+name+" has a low battery"+b)
		}
		notices = append(notices, w.temperatures(ctx, s.ID, name, d, tempLimits, covered, f.Now, &temps)...)
	}
	for in, names := range failed {
		slices.Sort(names)
		notices = append(notices, "integration "+in+", offline with it: "+strings.Join(names, ", "))
	}
	notices = append(notices, windowNotices(windows, roles)...)
	w.forget(ctx, s.ID, roles, known)
	w.dropTemps(ctx, s.ID, tempLimits, f.Now)
	w.mu.Lock()
	if w.notices == nil {
		w.notices, w.at = map[string][]string{}, map[string]time.Time{}
	}
	w.notices[s.ID], w.at[s.ID] = notices, time.Now()
	w.mu.Unlock()

	count := deviceCount(total, total-online, critical, planned) + temps.line(len(tempLimits))
	switch {
	case len(roles) == 0:
		return s.ID + " down no device has a fleet label in Home Assistant"
	case critical > 0:
		return s.ID + " down " + count
	}
	return fmt.Sprintf("%s up %dms %s", s.ID, ms(took), count)
}

// deviceCount is the check's line: "7 of 7 devices online", or how many are offline and, in brackets, what is known of them: "1 of 7 devices offline (planned)".
// critical ones are offline with no window for it, and for longer than the grace. A word without a number speaks for all that are offline. The status page reads
// this line to colour it (rootiest-hub, internal/status/devices.go).
func deviceCount(total, offline, critical, planned int) string {
	of := " of " + plural(strconv.Itoa(total), "device")
	if offline == 0 {
		return strconv.Itoa(total) + of + " online"
	}
	line := strconv.Itoa(offline) + of + " offline"
	switch {
	case critical == offline:
		return line + " (critical)"
	case planned == offline:
		return line + " (planned)"
	}
	var what []string
	if critical > 0 {
		what = append(what, fmt.Sprintf("%d critical", critical))
	}
	if planned > 0 {
		what = append(what, fmt.Sprintf("%d planned", planned))
	}
	if len(what) == 0 {
		return line
	}
	return line + " (" + strings.Join(what, ", ") + ")"
}

// load returns what is known of a check's devices, from the store the first time.
func (w *DeviceWatch) load(ctx context.Context, check string) (map[string]state.Device, error) {
	if k := w.known[check]; k != nil {
		return k, nil
	}
	k, temps := map[string]state.Device{}, map[string]sensorTemp{}
	if w.Store != nil {
		list, err := w.Store.Devices(ctx, check)
		if err != nil {
			return nil, err
		}
		for _, v := range list {
			k[v.ID] = v
		}
		wrong, err := w.Store.WrongTemps(ctx, check)
		if err != nil {
			return nil, err
		}
		for _, e := range wrong {
			temps[e.Device] = sensorTemp{side: e.Event, from: e.At, told: true, name: e.Name}
		}
	}
	if w.known == nil {
		w.known, w.temps = map[string]map[string]state.Device{}, map[string]map[string]sensorTemp{}
	}
	w.known[check], w.temps[check] = k, temps
	return k, nil
}

// update takes in what a device says now and returns what is known of it. What could not be saved is not known either, so the next check tries again and
// a message is not sent twice.
func (w *DeviceWatch) update(ctx context.Context, check, id, name, role string, here bool, covered signal, reported time.Time, f hass.Fleet, known map[string]state.Device) state.Device {
	old, had := known[id]
	v := old
	v.Check, v.ID, v.Name = check, id, name
	var events []state.DeviceEvent
	event := func(what string, at time.Time) {
		events = append(events, state.DeviceEvent{Check: check, Device: id, Name: name, Event: what, At: at})
	}
	if !had { // one that should be on gets the grace first; one that is normally off is simply off
		v.Online, v.Since = here && !covered.has(signalOnline) || role != labelWake, f.Now
	}
	if here && covered.has(signalOnline) { // it only seems to be there: nothing is learned from that
		return v
	}
	switch {
	case here && !v.Online:
		v.Online, v.Since, v.Down = true, f.Now, time.Time{}
		event(state.DeviceOnline, f.Now)
	case here:
		v.Down = time.Time{}
	case v.Online && v.Down.IsZero():
		v.Down = f.Now
	case v.Online && f.Now.Sub(v.Down) >= deviceGrace:
		v.Online, v.Since, v.Down = false, v.Down, time.Time{}
		event(state.DeviceOffline, v.Since)
	}
	// Home Assistant writes every entity anew when it starts, so a report from then is only taken when nothing better is known.
	if here && !covered.has(signalReadings) && reported.After(v.Seen) && (v.Seen.IsZero() || reported.After(f.Start.Add(deviceSettle))) {
		v.Seen = reported
	}
	if had && len(events) == 0 && v.Name == old.Name && v.Down.Equal(old.Down) && v.Seen.Sub(old.Seen) < deviceSeenEvery {
		return v
	}
	if w.Store != nil {
		if err := w.Store.SaveDevice(ctx, v, events...); err != nil {
			log.Printf("%s: saving a device: %v", check, err)
			if had {
				return old
			}
			return v
		}
	}
	known[id] = v
	if role == labelWake && had && v.Online && !old.Online && !covered.has(signalOffline) && w.Tell != nil {
		w.Tell(name+" woke up", fmt.Sprintf("%s came online at %s. It had been off since %s.", name, stamp(v.Since), stamp(old.Since)))
	}
	return v
}

// forget drops the devices that have lost their label.
func (w *DeviceWatch) forget(ctx context.Context, check string, roles map[string]string, known map[string]state.Device) {
	for id := range known {
		if roles[id] != "" {
			continue
		}
		if w.Store != nil {
			if err := w.Store.ForgetDevice(ctx, check, id); err != nil {
				log.Printf("%s: forgetting a device: %v", check, err)
				continue
			}
		}
		delete(known, id)
	}
}

// deviceLabels reads the labels: each device's role and its limit on silence, and a notice for each label that does nothing.
func deviceLabels(f hass.Fleet) (roles map[string]string, limits map[string]time.Duration, notices []string) {
	roles, limits = map[string]string{}, map[string]time.Duration{}
	names := map[string]string{}
	for _, d := range f.Devices {
		names[d.ID] = deviceName(d)
	}
	on := map[string][]string{}
	for _, l := range f.Labels {
		on[l.Label] = l.Devices
		switch {
		case sensorLabel(l.Label): // sensorLimits has them
		case !slices.Contains(deviceRoles, l.Label) && !labelSilent.MatchString(l.Label):
			notices = append(notices, "label "+l.Label+" is not one Hermes knows")
		case len(l.Devices) == 0:
			notices = append(notices, "label "+l.Label+" is on no device")
		}
	}
	for _, role := range deviceRoles {
		for _, id := range on[role] {
			if have := roles[id]; have != "" {
				notices = append(notices, "device "+names[id]+" has both labels "+have+" and "+role+": "+have+" counts")
				continue
			}
			roles[id] = role
		}
	}
	for label, ids := range on {
		m := labelSilent.FindStringSubmatch(label)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		limit := time.Duration(n) * time.Hour
		if m[2] == "d" {
			limit *= 24
		}
		for _, id := range ids {
			if r := roles[id]; r != labelCritical && r != labelWatch {
				notices = append(notices, "device "+names[id]+" has "+label+" but neither fleet_watch nor fleet_critical")
			}
			if limits[id] == 0 || limit < limits[id] {
				limits[id] = limit
			}
		}
	}
	return roles, limits, notices
}

// deviceName is a device's name on one line.
func deviceName(d hass.FleetDevice) string {
	if n := strings.Join(strings.Fields(d.Name), " "); n != "" {
		return n
	}
	return d.ID
}

func passive(e hass.FleetEntity) bool {
	domain, _, _ := strings.Cut(e.ID, ".")
	return slices.Contains(passiveDomains, domain)
}

// gone says whether an entity tells that its device is away. Besides an unavailable one that is a connectivity sensor that is off: Home Assistant keeps
// its state while the device is disconnected, so the state alone is no sign of life.
func gone(e hass.FleetEntity) bool {
	return e.State == "unavailable" || e.State == "off" && e.Class == "connectivity" && strings.HasPrefix(e.ID, "binary_sensor.")
}

// deviceHere says whether a device is available: one of its entities has a state, or none says it is away. An unknown state says neither.
func deviceHere(d hass.FleetDevice) bool {
	count := func(all bool) (states, away int) {
		for _, e := range d.Entities {
			switch {
			case !all && passive(e):
			case gone(e):
				away++
			case e.State != "unknown":
				states++
			}
		}
		return states, away
	}
	states, away := count(false)
	if states+away == 0 && !slices.ContainsFunc(d.Entities, func(e hass.FleetEntity) bool { return !passive(e) }) {
		states, away = count(true) // a device of buttons only
	}
	return states > 0 || away == 0
}

// deviceReported is when a device last reported anything; zero when it has no state now.
func deviceReported(d hass.FleetDevice) time.Time {
	var at float64
	for _, e := range d.Entities {
		if !passive(e) && !gone(e) && e.State != "unknown" {
			at = max(at, e.Reported)
		}
	}
	if at == 0 {
		return time.Time{}
	}
	return hass.Epoch(at)
}

// failedIntegration names the integration an offline device depends on, and its state, when none of its entities comes from one that is loaded.
func failedIntegration(d hass.FleetDevice) string {
	why := ""
	for _, e := range d.Entities {
		if e.Entry == "" || e.Entry == "loaded" {
			return ""
		}
		if why == "" {
			why = e.Integration + " is not loaded (" + e.Entry + ")"
		}
	}
	return why
}

// deviceBattery says why a device's battery is low (" (12%)", " (it says so itself, at 57%)"), or nothing when it is not.
func deviceBattery(d hass.FleetDevice) string {
	flag, pct := false, -1.0
	for _, e := range d.Entities {
		if e.Class != "battery" {
			continue
		}
		if strings.HasPrefix(e.ID, "binary_sensor.") {
			flag = flag || e.State == "on"
		} else if v, err := strconv.ParseFloat(e.State, 64); err == nil && v >= 0 && (pct < 0 || v < pct) {
			pct = v
		}
	}
	switch {
	case pct >= 0 && pct < deviceLowBattery:
		return fmt.Sprintf(" (%.0f%%)", pct)
	case flag && pct >= 0:
		return fmt.Sprintf(" (it says so itself, at %.0f%%)", pct)
	case flag:
		return " (it says so itself)"
	}
	return ""
}

// wakeNotice is the line about a device that is normally off: while it is on, and for a day after.
func wakeNotice(v state.Device, name string, now time.Time) string {
	switch {
	case v.Online:
		return "device " + name + " awake since " + stamp(v.Since)
	case !v.Seen.IsZero() && now.Sub(v.Since) < deviceWokeFor:
		return "device " + name + " was awake, off again since " + stamp(v.Since)
	}
	return ""
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
