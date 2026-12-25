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

// Plan statuses.
const (
	PlanRunning = "running" // started and not finished: a crash leaves it here, and it is resumed
	PlanDone    = "done"
	PlanUndone  = "undone" // a step failed and the steps before it were undone: things are as they were
	PlanFailed  = "failed" // a step failed after the point of no return, or an undo failed: a person has to look
)

// Plan is the record of one promotion or failback (docs/rollout/failover.md, M4d).
type Plan struct {
	ID      string
	Group   string
	Kind    string   // promote, failback
	Steps   []string // the steps' names, in order
	Done    int      // how many steps have completed
	Status  string
	Error   string
	Created time.Time
	Updated time.Time
}

// CreatePlan records a new plan as running with no step done.
func (d *DB) CreatePlan(ctx context.Context, p Plan) error {
	steps, err := json.Marshal(p.Steps)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO failover_plans (id, grp, kind, steps, done, status, error, created, updated) VALUES (?, ?, ?, ?, 0, ?, '', ?, ?)`,
		p.ID, p.Group, p.Kind, string(steps), PlanRunning, p.Created.Unix(), p.Created.Unix())
	return err
}

// UpdatePlan records a plan's progress.
func (d *DB) UpdatePlan(ctx context.Context, id string, done int, status, errText string, now time.Time) error {
	r, err := d.db.ExecContext(ctx, `UPDATE failover_plans SET done = ?, status = ?, error = ?, updated = ? WHERE id = ?`, done, status, errText, now.Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return errors.New("no such plan: " + id)
	}
	return nil
}

const planColumns = `id, grp, kind, steps, done, status, error, created, updated`

func scanPlan(sc interface{ Scan(...any) error }) (Plan, error) {
	var p Plan
	var steps string
	var created, updated int64
	if err := sc.Scan(&p.ID, &p.Group, &p.Kind, &steps, &p.Done, &p.Status, &p.Error, &created, &updated); err != nil {
		return Plan{}, err
	}
	if err := json.Unmarshal([]byte(steps), &p.Steps); err != nil {
		return Plan{}, err
	}
	p.Created, p.Updated = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
	return p, nil
}

// GetPlan returns one plan, or nil.
func (d *DB) GetPlan(ctx context.Context, id string) (*Plan, error) {
	p, err := scanPlan(d.db.QueryRowContext(ctx, `SELECT `+planColumns+` FROM failover_plans WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// RunningPlan returns the group's plan that is still running (a crash interrupted it), or nil.
func (d *DB) RunningPlan(ctx context.Context, group string) (*Plan, error) {
	p, err := scanPlan(d.db.QueryRowContext(ctx, `SELECT `+planColumns+` FROM failover_plans WHERE grp = ? AND status = ? ORDER BY created DESC LIMIT 1`, group, PlanRunning))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// Plans lists a group's plans, newest first ("" for every group).
func (d *DB) Plans(ctx context.Context, group string, limit int) ([]Plan, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+planColumns+` FROM failover_plans WHERE ? = '' OR grp = ? ORDER BY created DESC LIMIT ?`, group, group, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Plan
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// StuckUpdates are the plans of updates that hold their service or group, newest first: the last plan of each when it is an update or the
// rollback of one and it failed or never ended.
func (d *DB) StuckUpdates(ctx context.Context) ([]Plan, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+planColumns+` FROM failover_plans AS p WHERE status IN (?, ?) AND kind IN ('update', 'update-rollback')
		AND NOT EXISTS (SELECT 1 FROM failover_plans AS q WHERE q.grp = p.grp AND q.created > p.created) ORDER BY created DESC`, PlanFailed, PlanRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Plan
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
