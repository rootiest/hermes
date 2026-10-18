// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Notification statuses (docs/notify.md).
const (
	NotifyDelivered   = "delivered"    // at least what the route asks for took the message
	NotifyFailed      = "failed"       // no notifier took it
	NotifySuppressed  = "suppressed"   // the same key and severity was sent within the dedupe window
	NotifyRateLimited = "rate-limited" // a rate limit of the manifest held it back
)

// NotifyAttempt is one try at one endpoint of one notifier.
type NotifyAttempt struct {
	At       time.Time `json:"at"`
	Notifier string    `json:"notifier"`
	Endpoint string    `json:"endpoint"`
	OK       bool      `json:"ok"`
	Error    string    `json:"error,omitempty"`
}

// NotifyMessage is one notification as the log keeps it, with its attempts.
type NotifyMessage struct {
	ID              int64           `json:"id"`
	Created         time.Time       `json:"created"`
	Source          string          `json:"source"`
	Severity        string          `json:"severity"`
	Route           string          `json:"route"`
	Key             string          `json:"key,omitempty"`
	Title           string          `json:"title,omitempty"`
	Body            string          `json:"body"`
	Tags            []string        `json:"tags,omitempty"`
	Status          string          `json:"status"`
	SuppressedCount int             `json:"suppressed_count,omitempty"` // on a delivered message: how many later ones it suppressed
	LastError       string          `json:"last_error,omitempty"`
	Attempts        []NotifyAttempt `json:"attempts,omitempty"`
}

// RecordNotify stores a message and its attempts in one transaction and returns its id.
func (d *DB) RecordNotify(ctx context.Context, m NotifyMessage) (int64, error) {
	tags, err := json.Marshal(m.Tags)
	if err != nil {
		return 0, err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO notify_messages
		(created, source, severity, route, dedupe_key, title, body, tags, status, suppressed_count, last_error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.Created.Unix(), m.Source, m.Severity, m.Route, m.Key, m.Title, m.Body, string(tags), m.Status, m.SuppressedCount, m.LastError)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for _, a := range m.Attempts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO notify_attempts (msg_id, at, notifier, endpoint, ok, error) VALUES (?, ?, ?, ?, ?, ?)`,
			id, a.At.Unix(), a.Notifier, a.Endpoint, b2i(a.OK), a.Error); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// CheckDedupe looks for a delivered message with the same non-empty key and the same severity created at or after since. A different severity is never a
// duplicate: a recovery (lower) or an escalation (higher) of the same key must go through. When one is found its suppressed count goes up and its id and
// the new count are returned.
func (d *DB) CheckDedupe(ctx context.Context, key, severity string, since time.Time) (id int64, count int, dup bool, err error) {
	if key == "" {
		return 0, 0, false, nil
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, false, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT id, suppressed_count FROM notify_messages
		WHERE dedupe_key = ? AND severity = ? AND created >= ? AND status = ? ORDER BY created DESC, id DESC LIMIT 1`,
		key, severity, since.Unix(), NotifyDelivered).Scan(&id, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	count++
	if _, err := tx.ExecContext(ctx, `UPDATE notify_messages SET suppressed_count = ? WHERE id = ?`, count, id); err != nil {
		return 0, 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, false, err
	}
	return id, count, true, nil
}

// CountSent counts delivered messages created at or after since: those with the key when key is not empty, all of them when it is.
func (d *DB) CountSent(ctx context.Context, key string, since time.Time) (int, error) {
	q, args := `SELECT COUNT(*) FROM notify_messages WHERE created >= ? AND status = ?`, []any{since.Unix(), NotifyDelivered}
	if key != "" {
		q += ` AND dedupe_key = ?`
		args = append(args, key)
	}
	var n int
	err := d.db.QueryRowContext(ctx, q, args...).Scan(&n)
	return n, err
}

// Notifications lists the newest messages first, with their attempts.
func (d *DB) Notifications(ctx context.Context, limit int) ([]NotifyMessage, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.db.QueryContext(ctx, `SELECT id, created, source, severity, route, dedupe_key, title, body, tags, status, suppressed_count, last_error
		FROM notify_messages ORDER BY created DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	var out []NotifyMessage
	for rows.Next() {
		var m NotifyMessage
		var created int64
		var tags string
		if err := rows.Scan(&m.ID, &created, &m.Source, &m.Severity, &m.Route, &m.Key, &m.Title, &m.Body, &tags, &m.Status, &m.SuppressedCount, &m.LastError); err != nil {
			rows.Close()
			return nil, err
		}
		m.Created = unixOrZero(created)
		_ = json.Unmarshal([]byte(tags), &m.Tags)
		out = append(out, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		arows, err := d.db.QueryContext(ctx, `SELECT at, notifier, endpoint, ok, error FROM notify_attempts WHERE msg_id = ? ORDER BY id`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for arows.Next() {
			var a NotifyAttempt
			var at int64
			var ok int
			if err := arows.Scan(&at, &a.Notifier, &a.Endpoint, &ok, &a.Error); err != nil {
				arows.Close()
				return nil, err
			}
			a.At, a.OK = unixOrZero(at), ok == 1
			out[i].Attempts = append(out[i].Attempts, a)
		}
		arows.Close()
	}
	return out, nil
}

// PruneNotifications deletes messages (and their attempts) created before a time and returns how many.
func (d *DB) PruneNotifications(ctx context.Context, before time.Time) (int64, error) {
	res, err := d.db.ExecContext(ctx, `DELETE FROM notify_messages WHERE created < ?`, before.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
