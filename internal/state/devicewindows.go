// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"strings"
	"time"
)

// DeviceWindow says that something about a device is known, so that it is not reported (docs/devices.md).
type DeviceWindow struct {
	ID        int64     `json:"id"`
	Check     string    `json:"check"`
	Device    string    `json:"device"`
	Name      string    `json:"name"`
	Starts    time.Time `json:"starts"`
	Ends      time.Time `json:"ends,omitzero"` // zero: open-ended
	UntilBack bool      `json:"until_back"`    // it closes by itself once the device has gone and is steadily online again
	Covers    []string  `json:"covers"`
	Reason    string    `json:"reason"`
	Notes     string    `json:"notes,omitempty"`
	Opened    time.Time `json:"opened"`
	Closed    time.Time `json:"closed,omitzero"`
	ClosedHow string    `json:"closed_how,omitempty"`
	WasAway   bool      `json:"was_away"`            // the device was seen unavailable while the window was open
	BackSince time.Time `json:"back_since,omitzero"` // and has been online since
	Reminded  time.Time `json:"reminded,omitzero"`
}

// How a device window was closed.
const (
	WindowClosedByHand = "by hand"
	WindowEnded        = "its time was up"
	WindowDeviceBack   = "the device is back"
)

// AddDeviceWindow opens a window and returns its number.
func (d *DB) AddDeviceWindow(ctx context.Context, w DeviceWindow) (int64, error) {
	r, err := d.db.ExecContext(ctx, `INSERT INTO device_windows (chk, device, name, starts, ends, until_back, covers, reason, notes, opened) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.Check, w.Device, w.Name, unixOf(w.Starts), unixOf(w.Ends), b2i(w.UntilBack), strings.Join(w.Covers, ","), w.Reason, w.Notes, unixOf(w.Opened))
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

// OpenDeviceWindows are the windows of a check, or of every check when it is empty, that are not closed, those that have not started included.
func (d *DB) OpenDeviceWindows(ctx context.Context, check string) ([]DeviceWindow, error) {
	return d.deviceWindows(ctx, `closed = 0 AND ? IN ('', chk) ORDER BY id`, check)
}

// DeviceWindows are all windows, the closed ones too, newest first.
func (d *DB) DeviceWindows(ctx context.Context) ([]DeviceWindow, error) {
	return d.deviceWindows(ctx, `1 ORDER BY id DESC`)
}

func (d *DB) deviceWindows(ctx context.Context, where string, args ...any) ([]DeviceWindow, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id, chk, device, name, starts, ends, until_back, covers, reason, notes, opened, closed, closed_how, was_away, back_since, reminded
		FROM device_windows WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceWindow
	for rows.Next() {
		var w DeviceWindow
		var starts, ends, opened, closed, back, reminded int64
		var covers string
		if err := rows.Scan(&w.ID, &w.Check, &w.Device, &w.Name, &starts, &ends, &w.UntilBack, &covers, &w.Reason, &w.Notes, &opened, &closed, &w.ClosedHow, &w.WasAway, &back, &reminded); err != nil {
			return nil, err
		}
		w.Covers = strings.Split(covers, ",")
		w.Starts, w.Ends, w.Opened, w.Closed, w.BackSince, w.Reminded = unixOrZero(starts), unixOrZero(ends), unixOrZero(opened), unixOrZero(closed), unixOrZero(back), unixOrZero(reminded)
		out = append(out, w)
	}
	return out, rows.Err()
}

// CloseDeviceWindow closes a window and says whether it was still open: the daemon and the command may both be at it.
func (d *DB) CloseDeviceWindow(ctx context.Context, id int64, at time.Time, how string) (bool, error) {
	r, err := d.db.ExecContext(ctx, `UPDATE device_windows SET closed = ?, closed_how = ? WHERE id = ? AND closed = 0`, unixOf(at), how, id)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

// TrackDeviceWindow keeps what the check has seen while a window is open: the device gone and back, and the last reminder.
func (d *DB) TrackDeviceWindow(ctx context.Context, w DeviceWindow) error {
	_, err := d.db.ExecContext(ctx, `UPDATE device_windows SET was_away = ?, back_since = ?, reminded = ? WHERE id = ? AND closed = 0`, b2i(w.WasAway), unixOf(w.BackSince), unixOf(w.Reminded), w.ID)
	return err
}
