// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Placement is the stored owner of one failover group (docs/rollout/failover.md, M4a).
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

// GroupMarker is what a backup of a group last said about the group's promoted marker (docs/rollout/gitea-move.md, docs/rollout/second-backup.md): a host that backs up two groups
// has a marker for each, and a group with two backups a marker on each, so the word is kept per group and backup.
type GroupMarker struct {
	Group string
	// Host is the backup that said it; "" for the word kept under the group alone, where an earlier build keeps its first backup's (BackupWord).
	Host    string
	Present bool
	// Since is when the backup's promotion began, as its marker says (zero: the marker does not say, or it is not present).
	Since time.Time
	Seen  time.Time
}

// Key is where the word is kept in GroupMarkers: "<group>@<host>", or the group alone when it has no host.
func (m GroupMarker) Key() string { return WordKey(m.Group, m.Host) }

// WordKey is GroupMarker.Key.
func WordKey(group, host string) string {
	if host == "" {
		return group
	}
	return group + "@" + host
}

// said says whether two rows hold the same word: heard at the same moment, of the same promotion.
func (m GroupMarker) said(o GroupMarker) bool {
	return m.Present == o.Present && m.Since.Equal(o.Since) && m.Seen.Equal(o.Seen)
}

// BackupWord is what host, one of group's backups, last said (words are GroupMarkers'). Every word is kept with its host. The first backup's is kept
// under the group alone as well, where a build from before that reads and writes it: the newer of the two is its word, so that neither a deploy nor
// a rollback forgets a promotion. The group's own row does not say whose word it is; ForgetWords removes one that is another host's.
func BackupWord(words map[string]GroupMarker, group, host string, first bool) (GroupMarker, bool) {
	w, ok := words[WordKey(group, host)]
	if first {
		if old, has := words[WordKey(group, "")]; has && (!ok || old.Seen.After(w.Seen)) {
			w, ok = old, true
		}
	}
	return w, ok
}

// groupKey is where a group's marker is kept: in the promoted_markers table, in the key column, under a name no host has. A new table would have
// bumped the schema, and a Hermes that is rolled back after a failed deploy refuses a schema it does not know (ErrNewer); the rows a build that
// knows only hosts left behind are ignored by it. A host's row ("g/c@atlas") is, to a build that knows only first backups, a group it does
// not have, and so ignored too.
const groupKey = "g/"

// present is how a word is kept in the present column: 0 not present, 1 present with no time, else the promotion's time in Unix seconds. A build
// that knows only present or not reads every non-zero value as present.
func present(m GroupMarker) int64 {
	switch {
	case !m.Present:
		return 0
	case m.Since.Unix() > 1:
		return m.Since.Unix()
	}
	return 1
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

// Markers returns the last word of every host that has been heard from, by host (the rows kept by group are not among them).
func (d *DB) Markers(ctx context.Context) (map[string]Marker, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT host, present, seen FROM promoted_markers WHERE host NOT LIKE 'g/%'`)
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

// SetGroupMarker records what a backup of a group said about the group's promoted marker, and when.
func (d *DB) SetGroupMarker(ctx context.Context, m GroupMarker) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO promoted_markers (host, present, seen) VALUES (?, ?, ?)
		ON CONFLICT(host) DO UPDATE SET present = excluded.present, seen = excluded.seen`, groupKey+m.Key(), present(m), m.Seen.Unix())
	return err
}

// SetBackupWord records the word of one of a group's backups, m.Host; the first backup's also under the group alone, for an earlier build (BackupWord),
// in one statement, so that the two rows never say different things.
func (d *DB) SetBackupWord(ctx context.Context, m GroupMarker, first bool) error {
	q, args := `(?, ?, ?)`, []any{groupKey + m.Key(), present(m), m.Seen.Unix()}
	if first {
		q, args = q+`, (?, ?, ?)`, append(args, groupKey+m.Group, present(m), m.Seen.Unix())
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO promoted_markers (host, present, seen) VALUES `+q+`
		ON CONFLICT(host) DO UPDATE SET present = excluded.present, seen = excluded.seen`, args...)
	return err
}

// ForgetWords drops the words about group that are no backup's of it, backups being the manifest's now: a host's that is no longer one (it must not
// speak for the group if it becomes one again, before it is asked), and the row under the group alone when it is the word of a host other than the
// first backup. That row then says nothing until the first backup is heard: not known is not present, and the recorded owner stands with it.
func (d *DB) ForgetWords(ctx context.Context, group string, backups []string) error {
	words, err := d.GroupMarkers(ctx)
	if err != nil || len(backups) == 0 {
		return err
	}
	forget := func(w GroupMarker) error {
		_, err := d.db.ExecContext(ctx, `DELETE FROM promoted_markers WHERE host = ?`, groupKey+w.Key())
		return err
	}
	shared, has := words[WordKey(group, "")]
	own, heard := words[WordKey(group, backups[0])]
	mine := heard && own.said(shared)
	for _, w := range words {
		if w.Group != group || w.Host == "" {
			continue
		}
		if has && !mine && w.Host != backups[0] && w.said(shared) {
			if err := forget(shared); err != nil {
				return err
			}
			has = false
		}
		if !slices.Contains(backups, w.Host) {
			if err := forget(w); err != nil {
				return err
			}
		}
	}
	return nil
}

// GroupMarkers returns the last word of every backup about its group's promoted marker, by GroupMarker.Key.
func (d *DB) GroupMarkers(ctx context.Context) (map[string]GroupMarker, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT host, present, seen FROM promoted_markers WHERE host LIKE 'g/%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]GroupMarker{}
	for rows.Next() {
		var key string
		var present, seen int64
		if err := rows.Scan(&key, &present, &seen); err != nil {
			return nil, err
		}
		k := key[len(groupKey):]
		m := GroupMarker{Group: k, Present: present != 0, Seen: time.Unix(seen, 0).UTC()}
		if i := strings.LastIndexByte(k, '@'); i >= 0 {
			m.Group, m.Host = k[:i], k[i+1:]
		}
		if present > 1 {
			m.Since = time.Unix(present, 0).UTC()
		}
		out[k] = m
	}
	return out, rows.Err()
}
