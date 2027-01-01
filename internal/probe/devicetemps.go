// Copyright (C) 2027 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"fmt"
	"log"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// The labels for temperature sensors (docs/devices.md). They go on the sensor (the entity), not on its device: a refrigerator has one for the fridge and one
// for the freezer, and a device in a room may also report its chip or the air outside as a temperature.

// labelIndoor marks a sensor that measures a room.
const labelIndoor = "fleet_indoor"

// labelLimit is the label with a limit: fleet_high_40f, fleet_low_10c, fleet_low_minus_10f. Home Assistant drops a minus sign from a label's id, hence the word.
var labelLimit = regexp.MustCompile(`^fleet_(low|high)_(minus_)?([0-9]{1,3})([cf])$`)

// Temperatures, in °C.
const (
	// A reading at or under tempMin or over tempMax is a fault, whatever the sensor measures: -127, -40 and 327.67 are what broken ones report.
	tempMin, tempMax = -40.0, 300.0
	// The same for a sensor in a room.
	roomMin, roomMax = -20.0, 60.0
	// roomLow is the temperature under which a room is dangerously cold: the heating has failed, and pipes are next.
	roomLow = 10.0
	// tempBack is how far inside its limit a temperature must be before it is right again, so that one at the limit does not send message after message.
	tempBack = 0.5
)

// tempGrace is how long a temperature must be past its limit before it counts: a door that is opened is not worth a message. A refrigerator
// whose door was left ajar was back in its range after some 17 minutes, so it is not much longer.
const tempGrace = 10 * time.Minute

// tempLimits are the limits of one sensor, in °C; infinite when there is none.
type tempLimits struct {
	low, high float64
	indoor    bool
}

// sensorTemp is what is known of a sensor with limits.
type sensorTemp struct {
	side string    // state.TempLow or state.TempHigh: past that limit; empty when it is not
	from time.Time // since when
	told bool      // it has been for longer than the grace: an event and a message
	name string
}

func toCelsius(v float64, unit string) (c float64, ok bool) {
	switch unit {
	case "°C":
		return v, true
	case "°F":
		return (v - 32) * 5 / 9, true
	case "K":
		return v - 273.15, true
	}
	return 0, false
}

// degrees writes a temperature in a sensor's unit, with one decimal at most: 48.2 °F, 50 °F.
func degrees(c float64, unit string) string {
	switch unit {
	case "°F":
		c = c*9/5 + 32
	case "K":
		c += 273.15
	}
	return strconv.FormatFloat(math.Round(c*10)/10, 'f', -1, 64) + " " + unit
}

func thermometer(e hass.FleetEntity) bool {
	return e.Class == "temperature" && strings.HasPrefix(e.ID, "sensor.")
}

// readTemp is a sensor's temperature in °C; ok is false when it has none.
func readTemp(e hass.FleetEntity) (c float64, ok bool) {
	v, err := strconv.ParseFloat(e.State, 64) // "unknown" and "unavailable" are no numbers
	if err != nil {
		return 0, false
	}
	return toCelsius(v, e.Unit)
}

// impossible says whether a temperature can only be a fault. It is written so that NaN is one.
func impossible(c float64, indoor bool) bool {
	if indoor {
		return !(c > roomMin && c <= roomMax)
	}
	return !(c > tempMin && c <= tempMax)
}

// sensorName is an entity's name on one line.
func sensorName(e hass.FleetEntity) string {
	if n := strings.Join(strings.Fields(e.Name), " "); n != "" {
		return n
	}
	return e.ID
}

// limitOf reads a label with a limit.
func limitOf(label string) (side string, c float64, ok bool) {
	m := labelLimit.FindStringSubmatch(label)
	if m == nil {
		return "", 0, false
	}
	v, _ := strconv.ParseFloat(m[3], 64)
	if m[2] != "" {
		v = -v
	}
	c, _ = toCelsius(v, map[string]string{"c": "°C", "f": "°F"}[m[4]])
	return map[string]string{"low": state.TempLow, "high": state.TempHigh}[m[1]], c, true
}

// sensorLabel says whether a label belongs on a temperature sensor.
func sensorLabel(label string) bool { return label == labelIndoor || labelLimit.MatchString(label) }

// sensorLimits are the limits of the sensors that have some, and a notice for each label that does nothing or cannot be right. Of two limits on the same
// side the stricter counts; one of its own replaces a room's.
func sensorLimits(f hass.Fleet, roles map[string]string) (limits map[string]tempLimits, notices []string) {
	usable, names := map[string]bool{}, map[string]string{}
	for _, d := range f.Devices {
		names[d.ID] = deviceName(d)
		if r := roles[d.ID]; r != labelCritical && r != labelWatch {
			continue
		}
		for _, e := range d.Entities {
			usable[e.ID] = thermometer(e)
		}
	}
	limits = map[string]tempLimits{}
	for _, l := range f.Labels {
		if !sensorLabel(l.Label) {
			continue
		}
		if len(l.Devices)+len(l.Entities) == 0 {
			notices = append(notices, "label "+l.Label+" is on no sensor")
		}
		for _, id := range l.Devices {
			notices = append(notices, "device "+names[id]+" has "+l.Label+", which belongs on its temperature sensor")
		}
		for _, id := range l.Entities {
			if !usable[id] {
				notices = append(notices, id+" has "+l.Label+" but is no temperature sensor of a device with fleet_watch or fleet_critical")
				continue
			}
			t, had := limits[id]
			if !had {
				t = tempLimits{low: math.Inf(-1), high: math.Inf(1)}
			}
			switch side, c, _ := limitOf(l.Label); side {
			case state.TempLow:
				t.low = max(t.low, c)
			case state.TempHigh:
				t.high = min(t.high, c)
			default:
				t.indoor = true
			}
			limits[id] = t
		}
	}
	for id, t := range limits {
		if t.indoor && math.IsInf(t.low, -1) {
			t.low = roomLow
			limits[id] = t
		}
		if t.low+2*tempBack >= t.high {
			notices = append(notices, id+" has a low limit that is not under its high one: neither counts")
			delete(limits, id)
		}
	}
	return limits, notices
}

// tempTally is what the check's line says of the temperatures: of the sensors with limits, how many are within them and how many are not (the rest cannot
// be told), and a line for each temperature that is wrong.
type tempTally struct {
	within, out int
	wrong       []string
}

func (t *tempTally) add(name, what string) {
	t.wrong = append(t.wrong, strings.ReplaceAll(name, ";", ",")+" "+what) // a semicolon is what parts the line
}

// line is the part of the check's line about temperatures, after the count of devices: "; 6 of 6 temperatures in range", or
// "; 1 of 6 temperatures out of range; Freezer temperature too high: 12 °F". It is empty when no sensor has limits and none is wrong. The status page reads
// it (rootiest-hub, internal/status/devices.go).
func (t *tempTally) line(total int) string {
	var b strings.Builder
	if total > 0 {
		n, how := t.within, "in"
		if t.out > 0 {
			n, how = t.out, "out of"
		}
		fmt.Fprintf(&b, "; %d of %s %s range", n, plural(strconv.Itoa(total), "temperature"), how)
		if unknown := total - t.within - t.out; unknown > 0 {
			fmt.Fprintf(&b, " (%d unknown)", unknown)
		}
	}
	slices.Sort(t.wrong)
	for _, l := range t.wrong {
		b.WriteString("; " + l)
	}
	return b.String()
}

// temperatures judges the temperatures of a device that is online, adds them to the tally and returns its notices.
func (w *DeviceWatch) temperatures(ctx context.Context, check, device string, d hass.FleetDevice, limits map[string]tempLimits, covered signal, now time.Time, tally *tempTally) []string {
	var notices []string
	for _, e := range d.Entities {
		if !thermometer(e) {
			continue
		}
		limit, limited := limits[e.ID]
		c, ok := readTemp(e)
		if covered.has(signalReadings | signalOnline) {
			ok = false
		}
		if ok && impossible(c, limit.indoor) {
			notices = append(notices, "device "+device+" reports an impossible temperature ("+e.ID+": "+degrees(c, e.Unit)+")")
			tally.add(sensorName(e), "impossible: "+degrees(c, e.Unit))
			ok = false // it says nothing about the limits either
		}
		if !limited {
			continue
		}
		if covered.has(signalReadings | signalOnline | signalTemperature) {
			if t := w.temps[check][e.ID]; !t.told { // what begins under a window is judged anew after it
				delete(w.temps[check], e.ID)
			}
			continue
		}
		if ok {
			w.judge(ctx, check, e, c, limit, now)
		}
		if t := w.temps[check][e.ID]; t.told {
			line := sensorName(e) + " " + sideWords(t.side) + " since " + stamp(t.from)
			what := "too low"
			if t.side == state.TempHigh {
				what = "too high"
			}
			if ok {
				line += " (" + degrees(c, e.Unit) + ")"
				what += ": " + degrees(c, e.Unit)
			}
			notices = append(notices, line)
			tally.out++
			tally.add(sensorName(e), what)
		} else if ok {
			tally.within++
		}
	}
	return notices
}

func sideWords(side string) string {
	if side == state.TempHigh {
		return "too warm"
	}
	return "too cold"
}

// judge compares a temperature with its sensor's limits. That it is past one for longer than the grace, and that it is right again, are an event and a message.
func (w *DeviceWatch) judge(ctx context.Context, check string, e hass.FleetEntity, c float64, limit tempLimits, now time.Time) {
	t := w.temps[check][e.ID]
	name := sensorName(e)
	if t.told {
		past := t.side == state.TempLow && c < limit.low+tempBack || t.side == state.TempHigh && c > limit.high-tempBack
		if past || !w.saveTemp(ctx, check, e.ID, name, state.TempRight, now) {
			return
		}
		delete(w.temps[check], e.ID)
		if w.Tell != nil {
			w.Tell(name+" is right again", fmt.Sprintf("%s is %s. It had been %s since %s.", name, degrees(c, e.Unit), sideWords(t.side), stamp(t.from)))
		}
		return
	}
	side, bound, word := "", 0.0, ""
	switch {
	case c < limit.low:
		side, bound, word = state.TempLow, limit.low, "under"
	case c > limit.high:
		side, bound, word = state.TempHigh, limit.high, "over"
	default:
		delete(w.temps[check], e.ID)
		return
	}
	if t.side != side {
		t = sensorTemp{side: side, from: now, name: name}
	}
	if now.Sub(t.from) >= tempGrace && w.saveTemp(ctx, check, e.ID, name, side, t.from) { // not saved: the next check tries again, so the message is not sent twice
		t.told = true
		if w.Alert != nil {
			body := fmt.Sprintf("%s is %s and has been %s %s since %s.", name, degrees(c, e.Unit), word, degrees(bound, e.Unit), stamp(t.from))
			freezing := limit.indoor && side == state.TempLow
			if freezing {
				body += " Check the heating: pipes can freeze."
			}
			w.Alert(name+" is "+sideWords(side), body, freezing)
		}
	}
	w.temps[check][e.ID] = t
}

// dropTemps forgets the sensors that have no limits any more: nothing else would end what is known of them.
func (w *DeviceWatch) dropTemps(ctx context.Context, check string, limits map[string]tempLimits, now time.Time) {
	for id, t := range w.temps[check] {
		if _, ok := limits[id]; !ok && (!t.told || w.saveTemp(ctx, check, id, t.name, state.TempRight, now)) {
			delete(w.temps[check], id)
		}
	}
}

// saveTemp keeps an event of a sensor; false when that failed.
func (w *DeviceWatch) saveTemp(ctx context.Context, check, id, name, event string, at time.Time) bool {
	if w.Store == nil {
		return true
	}
	if err := w.Store.AddDeviceEvent(ctx, state.DeviceEvent{Check: check, Device: id, Name: name, Event: event, At: at}); err != nil {
		log.Printf("%s: saving a temperature: %v", check, err)
		return false
	}
	return true
}
