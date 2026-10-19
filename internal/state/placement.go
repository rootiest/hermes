// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"time"
)

// Placement is the stored owner of one failover group (docs/m4.md, M4a).
type Placement struct {
	Group  string
	Owner  string
	Epoch  int64     // 1 for the first owner recorded, one more at every change
	Since  time.Time // when this owner was first recorded
	Reason string
}

// Marker is what a host last said about its promoted marker.
type Marker struct {
	Host    string
	Present bool
	Seen    time.Time
}

// SetPlacement records (or replaces) a group's placement.
func (d *DB) SetPlacement(ctx context.Context, p Placement) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO placement (grp, owner, epoch, since, reason) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(grp) DO UPDATE SET owner = excluded.owner, epoch = excluded.epoch, since = excluded.since, reason = excluded.reason`,
		p.Group, p.Owner, p.Epoch, p.Since.Unix(), p.Reason)
	return err
}

// Placements returns every recorded placement, by group.
func (d *DB) Placements(ctx context.Context) (map[string]Placement, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT grp, owner, epoch, since, reason FROM placement`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Placement{}
	for rows.Next() {
		var p Placement
		var since int64
		if err := rows.Scan(&p.Group, &p.Owner, &p.Epoch, &since, &p.Reason); err != nil {
			return nil, err
		}
		p.Since = time.Unix(since, 0).UTC()
		out[p.Group] = p
	}
	return out, rows.Err()
}

// SetMarker records what a host said about its promoted marker, and when.
func (d *DB) SetMarker(ctx context.Context, m Marker) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO promoted_markers (host, present, seen) VALUES (?, ?, ?)
		ON CONFLICT(host) DO UPDATE SET present = excluded.present, seen = excluded.seen`, m.Host, b2i(m.Present), m.Seen.Unix())
	return err
}

// Markers returns the last word of every host that has been heard from, by host.
func (d *DB) Markers(ctx context.Context) (map[string]Marker, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT host, present, seen FROM promoted_markers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Marker{}
	for rows.Next() {
		var m Marker
		var present int
		var seen int64
		if err := rows.Scan(&m.Host, &present, &seen); err != nil {
			return nil, err
		}
		m.Present, m.Seen = present != 0, time.Unix(seen, 0).UTC()
		out[m.Host] = m
	}
	return out, rows.Err()
}
