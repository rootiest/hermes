// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const (
	// windowSteady is how long a device must be online without a break before a window that waits for it closes.
	windowSteady = 30 * time.Minute
	// windowRemind is how often an open-ended window is brought to mind.
	windowRemind = 7 * 24 * time.Hour
)

// signal is something the check goes by, which a window can have it ignore.
type signal uint

const (
	signalOffline     signal = 1 << iota // the device is unavailable or silent
	signalReadings                       // what it reports
	signalOnline                         // that it is available
	signalBattery                        // its battery warnings
	signalTemperature                    // that a temperature is past its limit
)

// has says whether any of the signals is among them.
func (s signal) has(any signal) bool { return s&any != 0 }

// WindowCover is a value of what a device window covers.
type WindowCover struct {
	Name, What string
	holds      signal
}

// WindowCovers is all a window can cover. A new value is an entry here, and a line in docs/devices.md.
var WindowCovers = []WindowCover{
	{"offline", "the device is unavailable or silent", signalOffline},
	{"bad-data", "its readings are wrong: they are neither judged nor recorded", signalReadings},
	{"false-online", "it seems available when it is not: its being online is not believed", signalOnline},
	{"low-battery", "its battery warnings", signalBattery},
	{"temperature", "its temperatures are too low or too high", signalTemperature},
}

// WindowReason is a category of why a device window is opened.
type WindowReason struct {
	Name, What string
	NeedsNotes bool // the category alone says too little
}

// WindowReasons is all of them. A new one is an entry here, and a line in docs/devices.md.
var WindowReasons = []WindowReason{
	{Name: "maintenance", What: "work on the device or on something around it, changing batteries"},
	{Name: "malfunction", What: "the device does not work properly"},
	{Name: "relocation", What: "it is being moved to another place"},
	{Name: "battery", What: "a low or wrongly measured battery"},
	{Name: "power", What: "its mains power"},
	{Name: "signal", What: "its connection to the host or a relay"},
	{Name: "other", What: "anything else; needs --notes", NeedsNotes: true},
}

// held is what a window holds. A value that is not known holds nothing: that leads to a report too many, not to a missed one.
func held(w state.DeviceWindow) signal {
	var s signal
	for _, c := range WindowCovers {
		if slices.Contains(w.Covers, c.Name) {
			s |= c.holds
		}
	}
	return s
}

// windows are the windows of a check that are in force, by device. It closes those whose time is up.
func (w *DeviceWatch) windows(ctx context.Context, check string, now time.Time) (map[string][]state.DeviceWindow, error) {
	if w.Store == nil {
		return nil, nil
	}
	list, err := w.Store.OpenDeviceWindows(ctx, check)
	if err != nil {
		return nil, err
	}
	out := map[string][]state.DeviceWindow{}
	for _, win := range list {
		switch {
		case !win.Ends.IsZero() && !now.Before(win.Ends):
			if _, err := w.Store.CloseDeviceWindow(ctx, win.ID, win.Ends, state.WindowEnded); err != nil {
				log.Printf("%s: closing a device window: %v", check, err)
			}
		case !now.Before(win.Starts):
			out[win.Device] = append(out[win.Device], w.remind(ctx, win, now))
		}
	}
	return out, nil
}

// remind sends the reminder of an open-ended window when it is due.
func (w *DeviceWatch) remind(ctx context.Context, win state.DeviceWindow, now time.Time) state.DeviceWindow {
	last := win.Starts
	if win.Reminded.After(last) {
		last = win.Reminded
	}
	if !win.Ends.IsZero() || w.Tell == nil || now.Sub(last) < windowRemind {
		return win
	}
	next := win
	next.Reminded = now
	if err := w.Store.TrackDeviceWindow(ctx, next); err != nil { // not sent either, or it would be sent every minute
		log.Printf("%s: a device window's reminder: %v", win.Check, err)
		return win
	}
	w.Tell(win.Name+" still has a device window", fmt.Sprintf("Open since %s: %s. Close it with: hermes devices close %d", stamp(win.Starts), windowSays(win), win.ID))
	return next
}

// coverage is what the windows of one device hold now. A window that waits for the device to be back is closed once it is; it still counts in this check.
func (w *DeviceWatch) coverage(ctx context.Context, windows []state.DeviceWindow, here bool, now time.Time) signal {
	var s signal
	for i, win := range windows {
		s |= held(win)
		if !win.UntilBack {
			continue
		}
		next := win
		switch {
		case !here:
			next.WasAway, next.BackSince = true, time.Time{}
		case win.WasAway && win.BackSince.IsZero():
			next.BackSince = now
		case win.WasAway && now.Sub(win.BackSince) >= windowSteady:
			closed, err := w.Store.CloseDeviceWindow(ctx, win.ID, now, state.WindowDeviceBack)
			if err != nil {
				log.Printf("%s: closing a device window: %v", win.Check, err)
			} else if closed && w.Tell != nil {
				w.Tell(win.Name+" is back", fmt.Sprintf("%s has been online since %s, so its device window is closed. It was: %s.", win.Name, stamp(win.BackSince), windowSays(win)))
			}
			continue
		}
		if next.WasAway != win.WasAway || !next.BackSince.Equal(win.BackSince) {
			if err := w.Store.TrackDeviceWindow(ctx, next); err != nil {
				log.Printf("%s: following a device window: %v", win.Check, err)
			}
			windows[i] = next
		}
	}
	return s
}

// windowNotices has a line for each window in force, so that none is forgotten.
func windowNotices(windows map[string][]state.DeviceWindow, roles map[string]string) []string {
	var out []string
	for id, list := range windows {
		for _, win := range list {
			line := "device " + win.Name + " planned: " + windowSays(win)
			switch {
			case roles[id] == "":
				line += "; it has no fleet label, so the window does nothing"
			case roles[id] == labelCritical && held(win).has(signalOffline|signalOnline|signalReadings):
				line += "; it is critical and protects nothing meanwhile"
			}
			out = append(out, line)
		}
	}
	return out
}

// windowSays is a window on one line: offline, bad-data (relocation), until it is back: moving to the attic.
func windowSays(w state.DeviceWindow) string {
	s := strings.Join(w.Covers, ", ") + " (" + w.Reason + "), " + WindowEnd(w)
	if w.Notes != "" {
		s += ": " + w.Notes
	}
	return s
}

// WindowEnd says when a window ends.
func WindowEnd(w state.DeviceWindow) string {
	switch {
	case w.Ends.IsZero() && w.UntilBack:
		return "until it is back"
	case w.Ends.IsZero():
		return "open-ended"
	case w.UntilBack:
		return "until it is back or " + stamp(w.Ends)
	}
	return "until " + stamp(w.Ends)
}
