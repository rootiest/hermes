// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"database/sql"
	"time"
)

// Device is what is known of a smart home device a devices check watches (docs/devices.md).
type Device struct {
	Check  string    `json:"check"`
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Online bool      `json:"online"`        // false only once it has been unavailable for longer than the grace
	Since  time.Time `json:"since"`         // online or offline since, as Hermes saw it
	Seen   time.Time `json:"seen,omitzero"` // when it last reported anything; zero when that has not been seen
	Down   time.Time `json:"down,omitzero"` // unavailable since, while it still counts as online
}

// Device events.
const (
	DeviceOffline = "offline"
	DeviceOnline  = "online"
)

// Events of a temperature sensor with limits. Their device is the sensor's entity id, which has a dot where a device's id has none.
const (
	TempLow   = "too-low"
	TempHigh  = "too-high"
	TempRight = "right" // within its limits again
)

// DeviceEvent is a device going offline (for longer than the grace) or coming back, or a temperature passing a limit.
type DeviceEvent struct {
	Check  string    `json:"check"`
	Device string    `json:"device"`
	Name   string    `json:"name"`
	Event  string    `json:"event"`
	At     time.Time `json:"at"`
}

// Devices are the devices of one check, or of every check when it is empty, by name.
func (d *DB) Devices(ctx context.Context, check string) ([]Device, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT chk, device, name, online, since, seen, down FROM devices WHERE ? IN ('', chk) ORDER BY chk, name, device`, check)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var v Device
		var since, seen, down int64
		if err := rows.Scan(&v.Check, &v.ID, &v.Name, &v.Online, &since, &seen, &down); err != nil {
			return nil, err
		}
		v.Since, v.Seen, v.Down = unixOrZero(since), unixOrZero(seen), unixOrZero(down)
		out = append(out, v)
	}
	return out, rows.Err()
}

// SaveDevice keeps what is known of a device and, in the same step, the events that led to it.
func (d *DB) SaveDevice(ctx context.Context, v Device, events ...DeviceEvent) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices (chk, device, name, online, since, seen, down) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chk, device) DO UPDATE SET name = excluded.name, online = excluded.online, since = excluded.since, seen = excluded.seen, down = excluded.down`,
		v.Check, v.ID, v.Name, b2i(v.Online), unixOf(v.Since), unixOf(v.Seen), unixOf(v.Down)); err != nil {
		return err
	}
	for _, e := range events {
		if err := addDeviceEvent(ctx, tx, e); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ForgetDevice drops a device that is no longer watched. Its events stay.
func (d *DB) ForgetDevice(ctx context.Context, check, id string) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM devices WHERE chk = ? AND device = ?`, check, id)
	return err
}

// AddDeviceEvent keeps an event that changes nothing else.
func (d *DB) AddDeviceEvent(ctx context.Context, e DeviceEvent) error {
	return addDeviceEvent(ctx, d.db, e)
}

func addDeviceEvent(ctx context.Context, x interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, e DeviceEvent) error {
	_, err := x.ExecContext(ctx, `INSERT INTO device_events (chk, device, name, event, at) VALUES (?, ?, ?, ?, ?)`, e.Check, e.Device, e.Name, e.Event, unixOf(e.At))
	return err
}

// WrongTemps are the latest event of each sensor of a check whose temperature is too low or too high.
func (d *DB) WrongTemps(ctx context.Context, check string) ([]DeviceEvent, error) {
	return d.deviceEvents(ctx, `WHERE event <> ? AND id IN (SELECT MAX(id) FROM device_events WHERE chk = ? AND event IN (?, ?, ?) GROUP BY device)`,
		TempRight, check, TempLow, TempHigh, TempRight)
}

// DeviceEvents are the latest events, newest first; limit 0 is all of them.
func (d *DB) DeviceEvents(ctx context.Context, limit int) ([]DeviceEvent, error) {
	if limit <= 0 {
		limit = -1
	}
	return d.deviceEvents(ctx, `ORDER BY at DESC, id DESC LIMIT ?`, limit)
}

func (d *DB) deviceEvents(ctx context.Context, which string, args ...any) ([]DeviceEvent, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT chk, device, name, event, at FROM device_events `+which, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceEvent
	for rows.Next() {
		var e DeviceEvent
		var at int64
		if err := rows.Scan(&e.Check, &e.Device, &e.Name, &e.Event, &at); err != nil {
			return nil, err
		}
		e.At = unixOrZero(at)
		out = append(out, e)
	}
	return out, rows.Err()
}
