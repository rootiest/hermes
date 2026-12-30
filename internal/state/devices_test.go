// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"testing"
	"time"
)

func TestDevices(t *testing.T) {
	db, p := open(t)
	ctx, t0 := context.Background(), time.Unix(1_800_000_000, 0).UTC()
	d := Device{Check: "ma", ID: "d1", Name: "Lamp", Online: true, Since: t0, Seen: t0, Down: t0.Add(time.Minute)}
	if err := db.SaveDevice(ctx, d); err != nil {
		t.Fatal(err)
	}
	d.Online, d.Since, d.Down = false, d.Down, time.Time{}
	if err := db.SaveDevice(ctx, d, DeviceEvent{Check: "ma", Device: "d1", Name: "Lamp", Event: DeviceOffline, At: d.Since}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveDevice(ctx, Device{Check: "ct", ID: "d2", Name: "Camera", Online: true, Since: t0}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, err := db.Devices(ctx, "ma"); err != nil || len(got) != 1 || got[0] != d {
		t.Errorf("after opening it again: %+v %v, want %+v", got, err, d)
	}
	if got, _ := db.Devices(ctx, ""); len(got) != 2 {
		t.Errorf("every check: %+v", got)
	}
	if err := db.ForgetDevice(ctx, "ma", "d1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.Devices(ctx, "ma"); len(got) != 0 {
		t.Errorf("forgotten: %+v", got)
	}
	if ev, err := db.DeviceEvents(ctx, 0); err != nil || len(ev) != 1 || ev[0].Event != DeviceOffline || !ev[0].At.Equal(d.Since) {
		t.Errorf("events outlast the device: %+v %v", ev, err)
	}
}

func TestUpgradeFrom13AddsDevices(t *testing.T) {
	old, p := open(t)
	for _, q := range []string{`DROP TABLE device_windows`, `DROP TABLE devices`, `DROP TABLE device_events`, `PRAGMA user_version = 13`} {
		if _, err := old.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.SaveDevice(context.Background(), Device{Check: "c", ID: "d", Since: time.Now()}); err != nil {
		t.Error(err)
	}
}
