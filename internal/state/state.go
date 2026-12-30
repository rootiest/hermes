// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package state is Hermes's own memory on one host: a small SQLite file (pure Go driver) holding what its tasks did. It is history, not
// configuration: the manifest stays the source of intent, and everything here can be rebuilt or dropped without losing a decision.
package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure Go driver, no cgo
)

// Run statuses.
const (
	StatusOK      = "ok"
	StatusFailed  = "failed"  // the task returned an error, or its plan was refused
	StatusTimeout = "timeout" // it ran past its timeout
	StatusPanic   = "panic"   // it panicked; only that task was affected
	// StatusInterrupted: Hermes was stopped (a restart, a deploy) during the run, and the run ended cleanly: nothing it started was left half-done, and
	// what it did not reach is taken by the next run. Not a failure: it is not shown on /problems. A run whose step in progress did not end in time is
	// a failure instead (tasks.Finisher).
	StatusInterrupted = "interrupted"
)

// Item outcomes.
const (
	ItemPlanned = "planned" // in a plan that was not applied (dry-run)
	ItemDone    = "done"    // applied
	ItemFailed  = "failed"  // applying it failed
	ItemSkipped = "skipped" // dropped when re-checked just before applying
)

// Run is one execution of one task.
type Run struct {
	ID       int64     `json:"id"`
	Task     string    `json:"task"`
	Mode     string    `json:"mode"` // the mode it actually ran in (the kill switch turns "on" into "dry-run")
	Applied  bool      `json:"applied"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Status   string    `json:"status"`
	Summary  string    `json:"summary,omitempty"`
	Error    string    `json:"error,omitempty"`
	Objects  int       `json:"objects"` // objects in the plan
	Bytes    int64     `json:"bytes"`   // bytes the plan would free (or freed)
	Manual   bool      `json:"manual,omitempty"`
	Items    []Item    `json:"items,omitempty"`
}

// Item is one object a run planned to remove, and what happened to it.
type Item struct {
	Kind    string `json:"kind"` // image, volume, container, build-cache, ...
	ID      string `json:"id"`
	Reason  string `json:"reason"`
	Bytes   int64  `json:"bytes,omitempty"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

// DB is an open state database.
type DB struct{ db *sql.DB }

// migrations are applied in order; PRAGMA user_version records how many have run. Append only: a released migration is never edited.
var migrations = []string{
	`CREATE TABLE task_runs (
		id       INTEGER PRIMARY KEY,
		task     TEXT    NOT NULL,
		mode     TEXT    NOT NULL,
		applied  INTEGER NOT NULL,
		started  INTEGER NOT NULL,
		finished INTEGER NOT NULL,
		status   TEXT    NOT NULL,
		summary  TEXT    NOT NULL DEFAULT '',
		error    TEXT    NOT NULL DEFAULT '',
		objects  INTEGER NOT NULL DEFAULT 0,
		bytes    INTEGER NOT NULL DEFAULT 0,
		manual   INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX task_runs_by_task ON task_runs (task, started DESC);
	CREATE TABLE task_items (
		run_id  INTEGER NOT NULL REFERENCES task_runs (id) ON DELETE CASCADE,
		seq     INTEGER NOT NULL,
		kind    TEXT    NOT NULL,
		id      TEXT    NOT NULL,
		reason  TEXT    NOT NULL DEFAULT '',
		bytes   INTEGER NOT NULL DEFAULT 0,
		outcome TEXT    NOT NULL,
		error   TEXT    NOT NULL DEFAULT '',
		PRIMARY KEY (run_id, seq)
	);`,
	// 2: the disk guard remembers what it stopped, so that a restart does not forget (and does not start what a person stopped).
	`CREATE TABLE guard (
		task       TEXT    PRIMARY KEY,
		tripped    INTEGER NOT NULL,
		stopped    TEXT    NOT NULL,
		free_bytes INTEGER NOT NULL
	);`,
	// 3: cron jobs that stay bash, seen through `hermes job run` (docs/rollout/tasks-and-icons.md, M2d): the last run and the last success of each.
	`CREATE TABLE jobs (
		name          TEXT    PRIMARY KEY,
		first_seen    INTEGER NOT NULL,
		last_started  INTEGER NOT NULL DEFAULT 0,
		last_finished INTEGER NOT NULL DEFAULT 0,
		last_exit     INTEGER NOT NULL DEFAULT 0,
		last_ok       INTEGER NOT NULL DEFAULT 0,
		runs          INTEGER NOT NULL DEFAULT 0
	);`,
	// 4: icon tracking (docs/rollout/tasks-and-icons.md, M2e). icon_upstream caches what rootiest-icons says about a file (it is rebuilt by the next fetch);
	// icon_records are deployments that cannot be read back, which only a person can state again: this table is why state.db is backed up.
	`CREATE TABLE icon_upstream (
		source        TEXT    PRIMARY KEY,
		sha256        TEXT    NOT NULL,
		commit_sha    TEXT    NOT NULL DEFAULT '',
		commit_date   INTEGER NOT NULL DEFAULT 0,
		commit_msg    TEXT    NOT NULL DEFAULT '',
		fetched_at    INTEGER NOT NULL,
		missing_since INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE icon_records (
		service       TEXT    NOT NULL,
		source        TEXT    NOT NULL,
		sha256        TEXT    NOT NULL,
		source_commit TEXT    NOT NULL DEFAULT '',
		deployed_at   INTEGER NOT NULL,
		note          TEXT    NOT NULL DEFAULT '',
		PRIMARY KEY (service, source)
	);`,
	// 5: shadow replication (docs/rollout/replication.md): one row per comparison of a replica with its source or the old pull's copy, and the differences it found. The exit
	// criterion (a week without a mismatch, per kind) is read from here.
	`CREATE TABLE replica_runs (
		id       INTEGER PRIMARY KEY,
		service  TEXT    NOT NULL,
		subject  TEXT    NOT NULL,
		kind     TEXT    NOT NULL,
		started  INTEGER NOT NULL,
		finished INTEGER NOT NULL,
		verdict  TEXT    NOT NULL,
		summary  TEXT    NOT NULL DEFAULT '',
		files    INTEGER NOT NULL DEFAULT 0,
		bytes    INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX replica_runs_by_subject ON replica_runs (service, subject, started DESC);
	CREATE TABLE replica_diffs (
		run_id INTEGER NOT NULL REFERENCES replica_runs (id) ON DELETE CASCADE,
		seq    INTEGER NOT NULL,
		what   TEXT    NOT NULL,
		kind   TEXT    NOT NULL,
		detail TEXT    NOT NULL DEFAULT '',
		PRIMARY KEY (run_id, seq)
	);`,
	// 6: the notification log: every message the notification function was given, and every attempt to deliver it (docs/notify.md).
	`CREATE TABLE notify_messages (
		id               INTEGER PRIMARY KEY,
		created          INTEGER NOT NULL,
		source           TEXT    NOT NULL,
		severity         TEXT    NOT NULL,
		route            TEXT    NOT NULL,
		dedupe_key       TEXT    NOT NULL DEFAULT '',
		title            TEXT    NOT NULL DEFAULT '',
		body             TEXT    NOT NULL,
		tags             TEXT    NOT NULL DEFAULT '[]',
		status           TEXT    NOT NULL,
		suppressed_count INTEGER NOT NULL DEFAULT 0,
		last_error       TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX notify_by_created ON notify_messages (created DESC, id DESC);
	CREATE INDEX notify_by_key ON notify_messages (dedupe_key, severity, created DESC);
	CREATE TABLE notify_attempts (
		id       INTEGER PRIMARY KEY,
		msg_id   INTEGER NOT NULL REFERENCES notify_messages (id) ON DELETE CASCADE,
		at       INTEGER NOT NULL,
		notifier TEXT    NOT NULL,
		endpoint TEXT    NOT NULL,
		ok       INTEGER NOT NULL,
		error    TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX notify_attempts_by_msg ON notify_attempts (msg_id, id);`,
	// 7: the outbox: a message no notifier took is kept and retried until it expires, and a message carries the id its first host gave it, so a relay or a
	// retry that arrives twice is recognised (docs/notify.md).
	`ALTER TABLE notify_messages ADD COLUMN origin_id TEXT NOT NULL DEFAULT '';
	ALTER TABLE notify_messages ADD COLUMN next_retry INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE notify_messages ADD COLUMN retries INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE notify_messages ADD COLUMN expires INTEGER NOT NULL DEFAULT 0;
	CREATE INDEX notify_by_origin ON notify_messages (origin_id) WHERE origin_id != '';
	CREATE INDEX notify_outbox ON notify_messages (status, next_retry) WHERE status = 'queued';`,
	// 8: the actions a notification carries (kept so a queued message is sent with them), and the nonces of action tokens that have been used, so a token
	// works once (docs/notify.md).
	`ALTER TABLE notify_messages ADD COLUMN actions_json TEXT NOT NULL DEFAULT '[]';
	CREATE TABLE action_nonces (
		nonce   TEXT    PRIMARY KEY,
		op      TEXT    NOT NULL,
		used_at INTEGER NOT NULL,
		expires INTEGER NOT NULL
	);`,
	// 9: placement (docs/rollout/failover.md, M4a): who serves each failover group, with an epoch that grows whenever the owner changes, and the promoted markers last
	// heard from each host, so that a host that stops answering is remembered as it was (fail static).
	`CREATE TABLE placement (
		grp    TEXT    PRIMARY KEY,
		owner  TEXT    NOT NULL,
		epoch  INTEGER NOT NULL,
		since  INTEGER NOT NULL,
		reason TEXT    NOT NULL DEFAULT ''
	);
	CREATE TABLE promoted_markers (
		host    TEXT    PRIMARY KEY,
		present INTEGER NOT NULL,
		seen    INTEGER NOT NULL
	);`,
	// 10: the shadow decider (docs/rollout/failover.md, M4c): the policy's state per group, kept across restarts, and the log of what it saw and would have done,
	// which `hermes failover report` compares with the bash watchers'.
	`CREATE TABLE failover_shadow (
		grp     TEXT    PRIMARY KEY,
		state   TEXT    NOT NULL,
		updated INTEGER NOT NULL
	);
	CREATE TABLE failover_events (
		id     INTEGER PRIMARY KEY,
		grp    TEXT    NOT NULL,
		at     INTEGER NOT NULL,
		kind   TEXT    NOT NULL,
		detail TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX failover_events_by_grp ON failover_events (grp, at);`,
	// 11: the executor's plans (docs/rollout/failover.md, M4d): every promotion and failback is a plan first, and each step is recorded as it completes, so that a
	// plan a crash interrupted is finished (or undone) from this record, never from the markers.
	`CREATE TABLE failover_plans (
		id       TEXT    PRIMARY KEY,
		grp      TEXT    NOT NULL,
		kind     TEXT    NOT NULL,
		steps    TEXT    NOT NULL,
		done     INTEGER NOT NULL DEFAULT 0,
		status   TEXT    NOT NULL,
		error    TEXT    NOT NULL DEFAULT '',
		created  INTEGER NOT NULL,
		updated  INTEGER NOT NULL
	);
	CREATE INDEX failover_plans_by_grp ON failover_plans (grp, created DESC);`,
	// 12: the owner's answers to failover requests (docs/rollout/failover.md, M4d E4d): a press of a signed Allow or Reject button, on the decider.
	`CREATE TABLE failover_answers (
		id       INTEGER PRIMARY KEY,
		grp      TEXT    NOT NULL,
		request  TEXT    NOT NULL,
		verb     TEXT    NOT NULL,
		at       INTEGER NOT NULL,
		by       TEXT    NOT NULL DEFAULT '',
		channel  TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX failover_answers_by_request ON failover_answers (grp, request, at);`,
	// 13: the event a notification is (docs/notify.md, events: a status Home Assistant acts on), as JSON {event, data}, so a queued one is sent as one.
	`ALTER TABLE notify_messages ADD COLUMN event_json TEXT NOT NULL DEFAULT '';`,
	// 14: the smart home devices a devices check watches (docs/devices.md): what is known of each, which outlasts a restart of Home Assistant, and when it
	// went offline and came back, which outlasts Home Assistant's own history.
	`CREATE TABLE devices (
		chk      TEXT    NOT NULL,
		device   TEXT    NOT NULL,
		name     TEXT    NOT NULL,
		online   INTEGER NOT NULL,
		since    INTEGER NOT NULL,
		seen     INTEGER NOT NULL DEFAULT 0,
		down     INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (chk, device)
	);
	CREATE TABLE device_events (
		id       INTEGER PRIMARY KEY,
		chk      TEXT    NOT NULL,
		device   TEXT    NOT NULL,
		name     TEXT    NOT NULL,
		event    TEXT    NOT NULL,
		at       INTEGER NOT NULL
	);
	CREATE INDEX device_events_by_at ON device_events (at);`,
	// 15: the device windows (docs/devices.md): what is known to be wrong with a device, so that it is not reported.
	`CREATE TABLE device_windows (
		id         INTEGER PRIMARY KEY,
		chk        TEXT    NOT NULL,
		device     TEXT    NOT NULL,
		name       TEXT    NOT NULL,
		starts     INTEGER NOT NULL,
		ends       INTEGER NOT NULL DEFAULT 0,
		until_back INTEGER NOT NULL DEFAULT 0,
		covers     TEXT    NOT NULL,
		reason     TEXT    NOT NULL,
		notes      TEXT    NOT NULL DEFAULT '',
		opened     INTEGER NOT NULL,
		closed     INTEGER NOT NULL DEFAULT 0,
		closed_how TEXT    NOT NULL DEFAULT '',
		was_away   INTEGER NOT NULL DEFAULT 0,
		back_since INTEGER NOT NULL DEFAULT 0,
		reminded   INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX device_windows_by_closed ON device_windows (closed);`,
}

// ErrNewer is returned for a database written by a newer Hermes: an older binary (a rollback) must not touch a schema it does not know.
var ErrNewer = errors.New("state database is from a newer Hermes")

// Open opens (creating it, and its directory, if needed) the state database at path and brings its schema up to date. It is safe to open the
// same file from the daemon and from the CLI at once (WAL, with a busy timeout).
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, err
	} else {
		f.Close()
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	d := &DB{db: sdb}
	if err := d.migrate(context.Background()); err != nil {
		sdb.Close()
		return nil, fmt.Errorf("state %s: %w", path, err)
	}
	return d, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

func (d *DB) migrate(ctx context.Context) error {
	var v int
	if err := d.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("%w (schema %d, this build knows %d)", ErrNewer, v, len(migrations))
	}
	for ; v < len(migrations); v++ {
		tx, err := d.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, v+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// RecordRun stores a run and its items in one transaction and returns its id.
func (d *DB) RecordRun(ctx context.Context, r Run) (int64, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO task_runs (task, mode, applied, started, finished, status, summary, error, objects, bytes, manual)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Task, r.Mode, b2i(r.Applied), r.Started.Unix(), r.Finished.Unix(), r.Status, r.Summary, r.Error, r.Objects, r.Bytes, b2i(r.Manual))
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for i, it := range r.Items {
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_items (run_id, seq, kind, id, reason, bytes, outcome, error) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, i, it.Kind, it.ID, it.Reason, it.Bytes, it.Outcome, it.Error); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

const runColumns = `id, task, mode, applied, started, finished, status, summary, error, objects, bytes, manual`

func scanRun(sc interface{ Scan(...any) error }) (Run, error) {
	var r Run
	var applied, manual int
	var started, finished int64
	if err := sc.Scan(&r.ID, &r.Task, &r.Mode, &applied, &started, &finished, &r.Status, &r.Summary, &r.Error, &r.Objects, &r.Bytes, &manual); err != nil {
		return Run{}, err
	}
	r.Applied, r.Manual = applied == 1, manual == 1
	r.Started, r.Finished = time.Unix(started, 0).UTC(), time.Unix(finished, 0).UTC()
	return r, nil
}

// Runs lists a task's runs, newest first, without their items. An empty task lists every task's runs.
func (d *DB) Runs(ctx context.Context, task string, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 20
	}
	q, args := `SELECT `+runColumns+` FROM task_runs`, []any{}
	if task != "" {
		q += ` WHERE task = ?`
		args = append(args, task)
	}
	rows, err := d.db.QueryContext(ctx, q+` ORDER BY started DESC, id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Last is a task's most recent run, or nil if it has none.
func (d *DB) Last(ctx context.Context, task string) (*Run, error) {
	r, err := scanRun(d.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM task_runs WHERE task = ? ORDER BY started DESC, id DESC LIMIT 1`, task))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Run is one run with its items, or nil if there is no such run.
func (d *DB) Run(ctx context.Context, id int64) (*Run, error) {
	r, err := scanRun(d.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM task_runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := d.db.QueryContext(ctx, `SELECT kind, id, reason, bytes, outcome, error FROM task_items WHERE run_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.Kind, &it.ID, &it.Reason, &it.Bytes, &it.Outcome, &it.Error); err != nil {
			return nil, err
		}
		r.Items = append(r.Items, it)
	}
	return &r, rows.Err()
}

// Prune deletes runs (and their items) that started before cutoff and returns how many.
func (d *DB) Prune(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := d.db.ExecContext(ctx, `DELETE FROM task_runs WHERE started < ?`, cutoff.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Guard is what the disk guard stopped, and when: it persists across restarts. A row exists only while the guard is tripped.
type Guard struct {
	Task      string
	Tripped   time.Time
	Stopped   []string // containers the guard stopped
	FreeBytes int64    // free space when it tripped
}

// SetGuard records (or replaces) a task's tripped state.
func (d *DB) SetGuard(ctx context.Context, g Guard) error {
	stopped, err := json.Marshal(g.Stopped)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO guard (task, tripped, stopped, free_bytes) VALUES (?, ?, ?, ?)
		ON CONFLICT(task) DO UPDATE SET tripped = excluded.tripped, stopped = excluded.stopped, free_bytes = excluded.free_bytes`,
		g.Task, g.Tripped.Unix(), string(stopped), g.FreeBytes)
	return err
}

// GetGuard returns a task's tripped state, or nil if it is not tripped.
func (d *DB) GetGuard(ctx context.Context, task string) (*Guard, error) {
	var g Guard
	var tripped int64
	var stopped string
	err := d.db.QueryRowContext(ctx, `SELECT task, tripped, stopped, free_bytes FROM guard WHERE task = ?`, task).Scan(&g.Task, &tripped, &stopped, &g.FreeBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g.Tripped = time.Unix(tripped, 0).UTC()
	if err := json.Unmarshal([]byte(stopped), &g.Stopped); err != nil {
		return nil, fmt.Errorf("guard %s: %w", task, err)
	}
	return &g, nil
}

// ClearGuard forgets a task's tripped state.
func (d *DB) ClearGuard(ctx context.Context, task string) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM guard WHERE task = ?`, task)
	return err
}

// Job is what is known of one cron job that is run through `hermes job run`. A zero LastFinished means it has never been seen to run.
type Job struct {
	Name         string
	FirstSeen    time.Time // when Hermes first heard of it (the daemon watching it, or its first run): "never ran" is counted from here
	LastStarted  time.Time
	LastFinished time.Time
	LastExit     int       // exit code of the last run
	LastOK       time.Time // when the last run that exited 0 finished
	Runs         int64
}

// SeenJob notes that a job exists (the daemon does this at start for every job in the manifest), without touching a run that is already recorded.
func (d *DB) SeenJob(ctx context.Context, name string, now time.Time) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO jobs (name, first_seen) VALUES (?, ?) ON CONFLICT(name) DO NOTHING`, name, now.Unix())
	return err
}

// RecordJob stores the end of a run: when it started and finished and how it exited. An exit of 0 also becomes the last success.
func (d *DB) RecordJob(ctx context.Context, name string, started, finished time.Time, exit int) error {
	ok := int64(0)
	if exit == 0 {
		ok = finished.Unix()
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO jobs (name, first_seen, last_started, last_finished, last_exit, last_ok, runs) VALUES (?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(name) DO UPDATE SET last_started = excluded.last_started, last_finished = excluded.last_finished, last_exit = excluded.last_exit,
			last_ok = CASE WHEN excluded.last_ok > 0 THEN excluded.last_ok ELSE jobs.last_ok END, runs = jobs.runs + 1`,
		name, started.Unix(), started.Unix(), finished.Unix(), exit, ok)
	return err
}

func scanJob(sc interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var first, started, finished, ok int64
	if err := sc.Scan(&j.Name, &first, &started, &finished, &j.LastExit, &ok, &j.Runs); err != nil {
		return Job{}, err
	}
	at := func(u int64) time.Time {
		if u == 0 {
			return time.Time{}
		}
		return time.Unix(u, 0).UTC()
	}
	j.FirstSeen, j.LastStarted, j.LastFinished, j.LastOK = at(first), at(started), at(finished), at(ok)
	return j, nil
}

const jobColumns = `name, first_seen, last_started, last_finished, last_exit, last_ok, runs`

// Job returns one job, or nil if it has never been seen.
func (d *DB) Job(ctx context.Context, name string) (*Job, error) {
	j, err := scanJob(d.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// Jobs lists every job, by name.
func (d *DB) Jobs(ctx context.Context) ([]Job, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Upstream is what rootiest-icons last said about one file: its hash (as served on the public icons URL) and the commit that last changed it.
type Upstream struct {
	Source       string
	SHA256       string
	Commit       string // the last commit that changed the file
	CommitDate   time.Time
	CommitMsg    string // its first line
	FetchedAt    time.Time
	MissingSince time.Time // zero while the file is there; when it was first found gone otherwise
}

func unixOrZero(u int64) time.Time {
	if u == 0 {
		return time.Time{}
	}
	return time.Unix(u, 0).UTC()
}

func unixOf(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// SetUpstream stores a successful fetch of a file, which also clears "missing".
func (d *DB) SetUpstream(ctx context.Context, u Upstream) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO icon_upstream (source, sha256, commit_sha, commit_date, commit_msg, fetched_at, missing_since) VALUES (?, ?, ?, ?, ?, ?, 0)
		ON CONFLICT(source) DO UPDATE SET sha256 = excluded.sha256, commit_sha = excluded.commit_sha, commit_date = excluded.commit_date,
			commit_msg = excluded.commit_msg, fetched_at = excluded.fetched_at, missing_since = 0`,
		u.Source, u.SHA256, u.Commit, unixOf(u.CommitDate), u.CommitMsg, u.FetchedAt.Unix())
	return err
}

// MarkUpstreamMissing notes that the file is not there any more, keeping what was known about it. The first time sticks.
func (d *DB) MarkUpstreamMissing(ctx context.Context, source string, now time.Time) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO icon_upstream (source, sha256, fetched_at, missing_since) VALUES (?, '', ?, ?)
		ON CONFLICT(source) DO UPDATE SET fetched_at = excluded.fetched_at, missing_since = CASE WHEN icon_upstream.missing_since = 0 THEN excluded.missing_since ELSE icon_upstream.missing_since END`,
		source, now.Unix(), now.Unix())
	return err
}

const upstreamColumns = `source, sha256, commit_sha, commit_date, commit_msg, fetched_at, missing_since`

func scanUpstream(sc interface{ Scan(...any) error }) (Upstream, error) {
	var u Upstream
	var date, fetched, missing int64
	if err := sc.Scan(&u.Source, &u.SHA256, &u.Commit, &date, &u.CommitMsg, &fetched, &missing); err != nil {
		return Upstream{}, err
	}
	u.CommitDate, u.FetchedAt, u.MissingSince = unixOrZero(date), unixOrZero(fetched), unixOrZero(missing)
	return u, nil
}

// Upstream returns what is known about one file, or nil if it was never fetched.
func (d *DB) Upstream(ctx context.Context, source string) (*Upstream, error) {
	u, err := scanUpstream(d.db.QueryRowContext(ctx, `SELECT `+upstreamColumns+` FROM icon_upstream WHERE source = ?`, source))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// Upstreams lists everything known, by source.
func (d *DB) Upstreams(ctx context.Context) ([]Upstream, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+upstreamColumns+` FROM icon_upstream ORDER BY source`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Upstream
	for rows.Next() {
		u, err := scanUpstream(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// IconRecord says that a service's deployment of a source file was made with the bytes of that file as of a commit.
type IconRecord struct {
	Service      string
	Source       string
	SHA256       string // of the upstream file as it was at SourceCommit
	SourceCommit string
	DeployedAt   time.Time
	Note         string
}

// PutIconRecord stores a record, replacing an earlier one for the same service and source.
func (d *DB) PutIconRecord(ctx context.Context, r IconRecord) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO icon_records (service, source, sha256, source_commit, deployed_at, note) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(service, source) DO UPDATE SET sha256 = excluded.sha256, source_commit = excluded.source_commit, deployed_at = excluded.deployed_at, note = excluded.note`,
		r.Service, r.Source, r.SHA256, r.SourceCommit, r.DeployedAt.Unix(), r.Note)
	return err
}

func scanIconRecord(sc interface{ Scan(...any) error }) (IconRecord, error) {
	var r IconRecord
	var at int64
	if err := sc.Scan(&r.Service, &r.Source, &r.SHA256, &r.SourceCommit, &at, &r.Note); err != nil {
		return IconRecord{}, err
	}
	r.DeployedAt = unixOrZero(at)
	return r, nil
}

const recordColumns = `service, source, sha256, source_commit, deployed_at, note`

// IconRecord returns one record, or nil if there is none.
func (d *DB) IconRecord(ctx context.Context, service, source string) (*IconRecord, error) {
	r, err := scanIconRecord(d.db.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM icon_records WHERE service = ? AND source = ?`, service, source))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// IconRecords lists every record, by service and source.
func (d *DB) IconRecords(ctx context.Context) ([]IconRecord, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+recordColumns+` FROM icon_records ORDER BY service, source`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IconRecord
	for rows.Next() {
		r, err := scanIconRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Replica verdicts. error means the comparison could not be made (the owner did not answer, a copy failed): it is a gap in the evidence, not a difference.
const (
	VerdictMatch     = "match"
	VerdictExplained = "explained"
	VerdictMismatch  = "mismatch"
	VerdictError     = "error"
	// VerdictInstalled is a fallback's run once Hermes installs the standby copies (the cutover): the copy was installed, or was already there.
	VerdictInstalled = "installed"
)

// ReplicaDiff is one difference a comparison found.
type ReplicaDiff struct {
	What   string `json:"what"` // a table, a path
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

// ReplicaRun is one comparison of a replica with what it copies.
type ReplicaRun struct {
	ID       int64         `json:"id"`
	Service  string        `json:"service"`
	Subject  string        `json:"subject"` // the data compared: a database or a tree, as the manifest names it
	Kind     string        `json:"kind"`    // sqlite, files, boltdb
	Started  time.Time     `json:"started"`
	Finished time.Time     `json:"finished"`
	Verdict  string        `json:"verdict"`
	Summary  string        `json:"summary,omitempty"`
	Files    int           `json:"files,omitempty"`
	Bytes    int64         `json:"bytes,omitempty"`
	Diffs    []ReplicaDiff `json:"diffs,omitempty"`
}

// RecordReplicaRun stores a comparison and its differences.
func (d *DB) RecordReplicaRun(ctx context.Context, r ReplicaRun) (int64, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO replica_runs (service, subject, kind, started, finished, verdict, summary, files, bytes) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Service, r.Subject, r.Kind, r.Started.Unix(), r.Finished.Unix(), r.Verdict, r.Summary, r.Files, r.Bytes)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for i, df := range r.Diffs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO replica_diffs (run_id, seq, what, kind, detail) VALUES (?, ?, ?, ?, ?)`, id, i, df.What, df.Kind, df.Detail); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// ReplicaRuns lists comparisons of one service (and one subject when subject is not empty), newest first, since a time, with their differences.
func (d *DB) ReplicaRuns(ctx context.Context, service, subject string, since time.Time, limit int) ([]ReplicaRun, error) {
	q := `SELECT id, service, subject, kind, started, finished, verdict, summary, files, bytes FROM replica_runs WHERE service = ? AND started >= ?`
	args := []any{service, since.Unix()}
	if subject != "" {
		q += ` AND subject = ?`
		args = append(args, subject)
	}
	q += ` ORDER BY started DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []ReplicaRun
	for rows.Next() {
		var r ReplicaRun
		var st, fin int64
		if err := rows.Scan(&r.ID, &r.Service, &r.Subject, &r.Kind, &st, &fin, &r.Verdict, &r.Summary, &r.Files, &r.Bytes); err != nil {
			rows.Close()
			return nil, err
		}
		r.Started, r.Finished = time.Unix(st, 0).UTC(), time.Unix(fin, 0).UTC()
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		drows, err := d.db.QueryContext(ctx, `SELECT what, kind, detail FROM replica_diffs WHERE run_id = ? ORDER BY seq`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for drows.Next() {
			var df ReplicaDiff
			if err := drows.Scan(&df.What, &df.Kind, &df.Detail); err != nil {
				drows.Close()
				return nil, err
			}
			out[i].Diffs = append(out[i].Diffs, df)
		}
		drows.Close()
	}
	return out, nil
}

// ReplicaStat summarises one subject's comparisons since a time.
type ReplicaStat struct {
	Service      string
	Subject      string
	Kind         string
	Runs         int
	Matches      int
	Explained    int
	Mismatches   int
	Errors       int
	Installed    int       // runs that installed the standby copy (or found it there): the cutover's
	First        time.Time // the first run in the window
	Last         time.Time // the latest run
	LastMismatch time.Time // zero if none in the window
	LastVerdict  string
	// Transient counts the mismatches that went away: the next comparison of the subject (errors do not count) matched, was explained, or installed. A copy
	// that really differs keeps differing; a live table that changed between the two copies does not. LastLasting is the last mismatch that did not go
	// away (including a latest one that has no next comparison yet), zero if none in the window.
	Transient   int
	LastLasting time.Time
	// RecentRuns and RecentTransient are the runs, and the transient mismatches, from the `recent` time passed to ReplicaStats on: the comparison's behaviour
	// now, apart from what an earlier fix of the manifest has already settled.
	RecentRuns      int
	RecentTransient int
}

// ReplicaStats summarises every subject's comparisons since a time, by service and subject; recent (not before since) starts the stretch that RecentRuns and
// RecentTransient count.
func (d *DB) ReplicaStats(ctx context.Context, since, recent time.Time) ([]ReplicaStat, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT service, subject, kind, started, verdict FROM replica_runs WHERE started >= ? ORDER BY service, subject, started, id`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReplicaStat
	pending := map[int]time.Time{} // per subject (its index in out): the latest mismatch no later comparison has settled yet
	for rows.Next() {
		var svc, sub, kind, verdict string
		var st int64
		if err := rows.Scan(&svc, &sub, &kind, &st, &verdict); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Service != svc || out[n-1].Subject != sub {
			out = append(out, ReplicaStat{Service: svc, Subject: sub, Kind: kind, First: time.Unix(st, 0).UTC()})
		}
		s := &out[len(out)-1]
		s.Runs++
		if !time.Unix(st, 0).Before(recent) {
			s.RecentRuns++
		}
		s.Last, s.LastVerdict = time.Unix(st, 0).UTC(), verdict
		switch verdict {
		case VerdictMatch:
			s.Matches++
		case VerdictExplained:
			s.Explained++
		case VerdictInstalled:
			s.Installed++
		case VerdictMismatch:
			s.Mismatches++
			s.LastMismatch = time.Unix(st, 0).UTC()
			if p := pending[len(out)-1]; !p.IsZero() {
				s.LastLasting = p // the one before it was followed by another mismatch, not by a match
			}
			pending[len(out)-1] = s.LastMismatch
		default:
			s.Errors++
		}
		if verdict == VerdictMatch || verdict == VerdictExplained || verdict == VerdictInstalled {
			if p := pending[len(out)-1]; !p.IsZero() {
				s.Transient++
				if !p.Before(recent) {
					s.RecentTransient++
				}
				delete(pending, len(out)-1)
			}
		}
	}
	for i, p := range pending {
		out[i].LastLasting = p
	}
	return out, rows.Err()
}

// PruneReplicaRuns deletes comparisons older than a time (their differences go with them) and says how many.
func (d *DB) PruneReplicaRuns(ctx context.Context, before time.Time) (int64, error) {
	res, err := d.db.ExecContext(ctx, `DELETE FROM replica_runs WHERE started < ?`, before.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// compactAt is how much of the file must be free pages, beside half of it, before Compact rewrites it.
const compactAt = 8 << 20

// Compact gives the space of deleted rows back to the disk when it is most of the file (VACUUM), and says whether it did. Deleting rows leaves the file as
// large as it was, and the backup copies the file. Others wait for it, a second or so for the tens of megabytes this file may hold.
func (d *DB) Compact(ctx context.Context) (bool, error) {
	var pages, free, size int64
	for q, v := range map[string]*int64{"page_count": &pages, "freelist_count": &free, "page_size": &size} {
		if err := d.db.QueryRowContext(ctx, `PRAGMA `+q).Scan(v); err != nil {
			return false, err
		}
	}
	if free*size < compactAt || 2*free < pages {
		return false, nil
	}
	if _, err := d.db.ExecContext(ctx, `VACUUM`); err != nil {
		return false, err
	}
	_, _ = d.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`) // now, if nobody reads: else the next checkpoint does it
	return true, nil
}

// RunsBetween lists the runs that started in [since, until), oldest first, that a digest reports: every run that did not end ok, and every run of
// itemsTask with its items (the update task's, whose items say what was updated, rolled back or failed). At most limit runs (the newest).
func (d *DB) RunsBetween(ctx context.Context, since, until time.Time, itemsTask string, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := d.db.QueryContext(ctx, `SELECT * FROM (SELECT `+runColumns+` FROM task_runs WHERE started >= ? AND started < ? AND (status != ? OR task = ?)
		ORDER BY started DESC, id DESC LIMIT ?) ORDER BY started, id`, since.Unix(), until.Unix(), StatusOK, itemsTask, limit)
	if err != nil {
		return nil, err
	}
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Task != itemsTask {
			continue
		}
		full, err := d.Run(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		if full != nil {
			out[i].Items = full.Items
		}
	}
	return out, nil
}
