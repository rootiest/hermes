// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// FailoverEvent is one thing the shadow decider saw or would have done (docs/rollout/failover.md, M4c).
type FailoverEvent struct {
	ID     int64
	Group  string
	At     time.Time
	Kind   string // checks, log, ask, promote, failback, notify, status, marker
	Detail string
}

// SaveShadow stores a group's policy state (JSON).
func (d *DB) SaveShadow(ctx context.Context, group string, state []byte, now time.Time) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO failover_shadow (grp, state, updated) VALUES (?, ?, ?)
		ON CONFLICT(grp) DO UPDATE SET state = excluded.state, updated = excluded.updated`, group, string(state), now.Unix())
	return err
}

// LoadShadow returns a group's stored policy state, or nil when there is none.
func (d *DB) LoadShadow(ctx context.Context, group string) ([]byte, time.Time, error) {
	var s string
	var updated int64
	err := d.db.QueryRowContext(ctx, `SELECT state, updated FROM failover_shadow WHERE grp = ?`, group).Scan(&s, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	return []byte(s), time.Unix(updated, 0).UTC(), nil
}

// RecordFailoverEvent appends an event.
func (d *DB) RecordFailoverEvent(ctx context.Context, e FailoverEvent) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO failover_events (grp, at, kind, detail) VALUES (?, ?, ?, ?)`, e.Group, e.At.Unix(), e.Kind, e.Detail)
	return err
}

// FailoverEvents lists a group's events from since on, oldest first ("" for every group); limit 0 is no limit.
func (d *DB) FailoverEvents(ctx context.Context, group string, since time.Time, limit int) ([]FailoverEvent, error) {
	q := `SELECT id, grp, at, kind, detail FROM failover_events WHERE at >= ? AND (? = '' OR grp = ?) ORDER BY at, id`
	args := []any{since.Unix(), group, group}
	if limit > 0 {
		// the newest limit, still oldest first
		q = `SELECT * FROM (SELECT id, grp, at, kind, detail FROM failover_events WHERE at >= ? AND (? = '' OR grp = ?) ORDER BY at DESC, id DESC LIMIT ?) ORDER BY at, id`
		args = append(args, limit)
	}
	rows, err := d.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FailoverEvent
	for rows.Next() {
		var e FailoverEvent
		var at int64
		if err := rows.Scan(&e.ID, &e.Group, &at, &e.Kind, &e.Detail); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// PruneFailoverEvents removes the events before cutoff.
func (d *DB) PruneFailoverEvents(ctx context.Context, before time.Time) (int64, error) {
	r, err := d.db.ExecContext(ctx, `DELETE FROM failover_events WHERE at < ?`, before.Unix())
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}
