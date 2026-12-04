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
	NotifyFailed      = "failed"       // no notifier took it and it was not kept (a relayed message, or no log to keep it in)
	NotifyQueued      = "queued"       // no notifier took it yet; it is kept and retried until it expires
	NotifyExpired     = "expired"      // it stayed queued past its expiry and was dropped, undelivered
	NotifySuppressed  = "suppressed"   // the same key and severity was sent within the dedupe window
	NotifyRateLimited = "rate-limited" // a rate limit of the manifest held it back
	NotifyHeld        = "held"         // this host was in a maintenance window (docs/maintenance.md): logged, not sent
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
	ActionsJSON     string          `json:"-"`                   // the actions the message carries, as JSON ("[]" for none)
	EventJSON       string          `json:"-"`                   // the event the message is, as JSON ("" for none)
	OriginID        string          `json:"origin_id,omitempty"` // the id the first host gave the message
	NextRetry       time.Time       `json:"next_retry,omitempty"`
	Retries         int             `json:"retries,omitempty"`
	Expires         time.Time       `json:"expires,omitempty"`
	Attempts        []NotifyAttempt `json:"attempts,omitempty"`
}

// RecordNotify stores a message and its attempts in one transaction and returns its id.
func (d *DB) RecordNotify(ctx context.Context, m NotifyMessage) (int64, error) {
	tags, err := json.Marshal(m.Tags)
	if err != nil {
		return 0, err
	}
	actions := m.ActionsJSON
	if actions == "" {
		actions = "[]"
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO notify_messages
		(created, source, severity, route, dedupe_key, title, body, tags, status, suppressed_count, last_error, origin_id, next_retry, retries, expires, actions_json, event_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.Created.Unix(), m.Source, m.Severity, m.Route, m.Key, m.Title, m.Body, string(tags), m.Status, m.SuppressedCount, m.LastError,
		m.OriginID, unixOf(m.NextRetry), m.Retries, unixOf(m.Expires), actions, m.EventJSON)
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

// CheckDedupe looks for a delivered or queued message (one that is on its way) with the same non-empty key and the same severity created at or after since.
// A different severity is never a duplicate: a recovery (lower) or an escalation (higher) of the same key must go through. When one is found its suppressed
// count goes up and its id and the new count are returned.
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
		WHERE dedupe_key = ? AND severity = ? AND created >= ? AND status IN (?, ?) ORDER BY created DESC, id DESC LIMIT 1`,
		key, severity, since.Unix(), NotifyDelivered, NotifyQueued).Scan(&id, &count)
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

// CountSent counts delivered and queued messages created at or after since: those with the key when key is not empty, all of them when it is.
func (d *DB) CountSent(ctx context.Context, key string, since time.Time) (int, error) {
	q, args := `SELECT COUNT(*) FROM notify_messages WHERE created >= ? AND status IN (?, ?)`, []any{since.Unix(), NotifyDelivered, NotifyQueued}
	if key != "" {
		q += ` AND dedupe_key = ?`
		args = append(args, key)
	}
	var n int
	err := d.db.QueryRowContext(ctx, q, args...).Scan(&n)
	return n, err
}

const notifyColumns = `id, created, source, severity, route, dedupe_key, title, body, tags, status, suppressed_count, last_error, origin_id, next_retry, retries, expires, actions_json, event_json`

func scanNotify(sc interface{ Scan(...any) error }) (NotifyMessage, error) {
	var m NotifyMessage
	var created, next, expires int64
	var tags string
	if err := sc.Scan(&m.ID, &created, &m.Source, &m.Severity, &m.Route, &m.Key, &m.Title, &m.Body, &tags, &m.Status, &m.SuppressedCount, &m.LastError,
		&m.OriginID, &next, &m.Retries, &expires, &m.ActionsJSON, &m.EventJSON); err != nil {
		return m, err
	}
	m.Created = unixOrZero(created)
	if next != 0 {
		m.NextRetry = unixOrZero(next)
	}
	if expires != 0 {
		m.Expires = unixOrZero(expires)
	}
	_ = json.Unmarshal([]byte(tags), &m.Tags)
	return m, nil
}

func (d *DB) queryNotify(ctx context.Context, withAttempts bool, q string, args ...any) ([]NotifyMessage, error) {
	rows, err := d.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []NotifyMessage
	for rows.Next() {
		m, err := scanNotify(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil || !withAttempts {
		return out, err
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

// Notifications lists the newest messages first, with their attempts.
func (d *DB) Notifications(ctx context.Context, limit int) ([]NotifyMessage, error) {
	if limit <= 0 {
		limit = 20
	}
	return d.queryNotify(ctx, true, `SELECT `+notifyColumns+` FROM notify_messages ORDER BY created DESC, id DESC LIMIT ?`, limit)
}

// HeldSince lists the messages a maintenance window held back, created at or after since, oldest first.
func (d *DB) HeldSince(ctx context.Context, since time.Time) ([]NotifyMessage, error) {
	return d.queryNotify(ctx, false, `SELECT `+notifyColumns+` FROM notify_messages WHERE status = ? AND created >= ? ORDER BY created, id`, NotifyHeld, since.Unix())
}

// FindOrigin returns the newest message that carries the id a first host gave it, so a relay or a retry that arrives twice is recognised.
func (d *DB) FindOrigin(ctx context.Context, originID string) (NotifyMessage, bool, error) {
	if originID == "" {
		return NotifyMessage{}, false, nil
	}
	got, err := d.queryNotify(ctx, false, `SELECT `+notifyColumns+` FROM notify_messages WHERE origin_id = ? ORDER BY created DESC, id DESC LIMIT 1`, originID)
	if err != nil || len(got) == 0 {
		return NotifyMessage{}, false, err
	}
	return got[0], true, nil
}

// DueOutbox returns queued messages whose retry time has come, oldest first, at most limit.
func (d *DB) DueOutbox(ctx context.Context, now time.Time, limit int) ([]NotifyMessage, error) {
	return d.queryNotify(ctx, false, `SELECT `+notifyColumns+` FROM notify_messages WHERE status = ? AND next_retry <= ? ORDER BY created, id LIMIT ?`,
		NotifyQueued, now.Unix(), limit)
}

// UpdateOutbox moves a queued message on: its status, when to try next (zero when it is done), how many retries it has had, the latest error and the
// attempts of this try. It only changes a message that is still queued, so a message another process delivered is left alone.
func (d *DB) UpdateOutbox(ctx context.Context, id int64, status string, next time.Time, retries int, lastErr string, attempts []NotifyAttempt) (bool, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE notify_messages SET status = ?, next_retry = ?, retries = ?, last_error = ? WHERE id = ? AND status = ?`,
		status, unixOf(next), retries, lastErr, id, NotifyQueued)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	for _, a := range attempts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO notify_attempts (msg_id, at, notifier, endpoint, ok, error) VALUES (?, ?, ?, ?, ?, ?)`,
			id, a.At.Unix(), a.Notifier, a.Endpoint, b2i(a.OK), a.Error); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// OutboxStats describes what is waiting: how many messages are queued and were created at or before olderThan, the oldest of them, the most retries any has
// had and the latest error of the oldest.
type OutboxStats struct {
	Count      int
	Oldest     time.Time
	MaxRetries int
	LastError  string
}

// StaleOutbox looks at the queued messages created at or before olderThan.
func (d *DB) StaleOutbox(ctx context.Context, olderThan time.Time) (OutboxStats, error) {
	var st OutboxStats
	var oldest sql.NullInt64
	if err := d.db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(created), COALESCE(MAX(retries), 0) FROM notify_messages WHERE status = ? AND created <= ?`,
		NotifyQueued, olderThan.Unix()).Scan(&st.Count, &oldest, &st.MaxRetries); err != nil {
		return st, err
	}
	if st.Count == 0 {
		return st, nil
	}
	st.Oldest = unixOrZero(oldest.Int64)
	err := d.db.QueryRowContext(ctx, `SELECT last_error FROM notify_messages WHERE status = ? AND created = ? ORDER BY id LIMIT 1`, NotifyQueued, oldest.Int64).Scan(&st.LastError)
	return st, err
}

// CountExpiredSince counts messages whose expiry fell at or after since and that were dropped undelivered.
func (d *DB) CountExpiredSince(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notify_messages WHERE status = ? AND expires >= ?`, NotifyExpired, since.Unix()).Scan(&n)
	return n, err
}

// PruneNotifications deletes messages (and their attempts) created before a time and returns how many. A message still queued is never pruned: the outbox
// expires it first, and the log says so.
func (d *DB) PruneNotifications(ctx context.Context, before time.Time) (int64, error) {
	res, err := d.db.ExecContext(ctx, `DELETE FROM notify_messages WHERE created < ? AND status != ?`, before.Unix(), NotifyQueued)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ConsumeActionNonce records that an action token's nonce has been used and reports whether it already had been. Nonces that have expired are forgotten
// (a token past its expiry is refused before its nonce is looked at).
func (d *DB) ConsumeActionNonce(ctx context.Context, nonce, op string, now, expires time.Time) (alreadyUsed bool, err error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM action_nonces WHERE expires < ?`, now.Unix()); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO action_nonces (nonce, op, used_at, expires) VALUES (?, ?, ?, ?) ON CONFLICT(nonce) DO NOTHING`,
		nonce, op, now.Unix(), expires.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 0, tx.Commit()
}

// NotificationsBetween lists, oldest first and without attempts, the messages created in [since, until) that a digest reports: those at one of
// severities, and those that never arrived (failed, expired or still queued) at any severity. At most limit (the newest).
func (d *DB) NotificationsBetween(ctx context.Context, since, until time.Time, severities []string, limit int) ([]NotifyMessage, error) {
	if limit <= 0 {
		limit = 1000
	}
	sevs, _ := json.Marshal(severities)
	return d.queryNotify(ctx, false, `SELECT * FROM (SELECT `+notifyColumns+` FROM notify_messages WHERE created >= ? AND created < ?
		AND (severity IN (SELECT value FROM json_each(?)) OR status IN (?, ?, ?)) ORDER BY created DESC, id DESC LIMIT ?) ORDER BY created, id`,
		since.Unix(), until.Unix(), string(sevs), NotifyFailed, NotifyExpired, NotifyQueued, limit)
}
