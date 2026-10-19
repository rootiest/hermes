// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"time"
)

// FailoverAnswer is the owner's answer to a failover request: allow or reject, when, who pressed (the device or the user) and on which channel.
type FailoverAnswer struct {
	Group   string
	Request string
	Verb    string
	At      time.Time
	By      string
	Channel string
}

// RecordFailoverAnswer keeps an answer.
func (d *DB) RecordFailoverAnswer(ctx context.Context, a FailoverAnswer) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO failover_answers (grp, request, verb, at, by, channel) VALUES (?, ?, ?, ?, ?, ?)`,
		a.Group, a.Request, a.Verb, a.At.UnixNano(), a.By, a.Channel)
	return err
}

// FailoverAnswers are the answers to one request, oldest first.
func (d *DB) FailoverAnswers(ctx context.Context, group, request string) ([]FailoverAnswer, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT grp, request, verb, at, by, channel FROM failover_answers WHERE grp = ? AND request = ? ORDER BY at, id`, group, request)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FailoverAnswer
	for rows.Next() {
		var a FailoverAnswer
		var at int64
		if err := rows.Scan(&a.Group, &a.Request, &a.Verb, &at, &a.By, &a.Channel); err != nil {
			return nil, err
		}
		a.At = time.Unix(0, at).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}
