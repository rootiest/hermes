// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure Go driver, no cgo
)

// Runner is a Gitea Actions runner that Gitea has not heard from.
type Runner struct {
	Name       string `json:"name"`
	LastOnline string `json:"last_online"` // "2006-01-02 15:04" UTC, as the status page shows it
}

// runnerWindow is how long a runner may stay silent before it counts as offline. A runner can be running and still offline (a bad token,
// no route to Gitea), which is what this finds.
const runnerWindow = 5 * time.Minute

// OfflineRunners opens Gitea's SQLite database read-only (with a 10 s busy timeout, as the bash heartbeat did) and lists the runners that are
// neither deleted, disabled nor ephemeral and have not been seen for five minutes. Reading the database needs no token.
func OfflineRunners(ctx context.Context, dbPath string, now time.Time) ([]Runner, error) {
	dsn := "file:" + (&url.URL{Path: dbPath}).EscapedPath() + "?mode=ro&_pragma=busy_timeout(10000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT name, strftime('%Y-%m-%d %H:%M', last_online, 'unixepoch') FROM action_runner
		WHERE (deleted IS NULL OR deleted = 0) AND is_disabled = 0 AND ephemeral = 0 AND last_online < ? ORDER BY name`,
		now.Add(-runnerWindow).Unix())
	if err != nil {
		return nil, fmt.Errorf("gitea runners: %w", err)
	}
	defer rows.Close()
	var out []Runner
	for rows.Next() {
		var r Runner
		if err := rows.Scan(&r.Name, &r.LastOnline); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// runnerCache keeps the answer for a minute: scans run every 15 seconds, and each read of Gitea's database can wait on its locks.
var runnerCache struct {
	sync.Mutex
	path string
	at   time.Time
	list []Runner
}

func cachedOfflineRunners(ctx context.Context, dbPath string, now time.Time) []Runner {
	runnerCache.Lock()
	defer runnerCache.Unlock()
	if runnerCache.path == dbPath && now.Sub(runnerCache.at) < time.Minute {
		return runnerCache.list
	}
	list, err := OfflineRunners(ctx, dbPath, now)
	if err != nil {
		list = nil // like the old check: a database that cannot be read says nothing
	}
	runnerCache.path, runnerCache.at, runnerCache.list = dbPath, now, list
	return list
}
