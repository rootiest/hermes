// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// BackupReport is one backup report file to publish: the restic job (deploy/restic in rootiest-hub) writes it, the status page reads it
// through Caddy's `import backup` at /backup/<ID>.json.
type BackupReport struct {
	ID   string
	Path string
}

// Backups serves the backup reports. A report keeps the time of the last backup, so a job that stops shows as stale on the status page even
// while this keeps running. A file that is missing or does not parse (being rewritten) is replaced by the last good copy, if there is one.
type Backups struct {
	paths map[string]string
	// Copy is the file deploy/restic/copy/copy.sh writes on this host after it copied the host's repository to the second account and checked
	// a restore from it ({"last_copy": ..., "last_copy_epoch": ...}). Its two fields are added to every report served, so the status page
	// shows both copies' ages. "" or a file that is not there (yet) adds nothing.
	Copy     string
	mu       sync.Mutex
	good     map[string][]byte
	goodCopy []byte
}

// NewBackups publishes the given reports.
func NewBackups(reports []BackupReport) *Backups {
	b := &Backups{paths: map[string]string{}, good: map[string][]byte{}}
	for _, r := range reports {
		b.paths[r.ID] = r.Path
	}
	return b
}

// validReport is true for a JSON object with a numeric last_backup_epoch, which is all the status page needs.
func validReport(raw []byte) bool {
	var v struct {
		Epoch *float64 `json:"last_backup_epoch"`
	}
	return json.Unmarshal(raw, &v) == nil && v.Epoch != nil
}

func (b *Backups) get(id string) ([]byte, bool) {
	path, ok := b.paths[id]
	if !ok {
		return nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if raw, err := os.ReadFile(path); err == nil && validReport(raw) {
		b.good[id] = raw
	}
	raw, ok := b.good[id]
	if !ok {
		return nil, false
	}
	return b.withCopy(raw), true
}

// withCopy adds last_copy and last_copy_epoch from the Copy file (or its last good version) to a report. Called with mu held.
func (b *Backups) withCopy(raw []byte) []byte {
	if b.Copy == "" {
		return raw
	}
	var c struct {
		At    json.RawMessage `json:"last_copy"`
		Epoch *float64        `json:"last_copy_epoch"`
	}
	if f, err := os.ReadFile(b.Copy); err == nil && json.Unmarshal(f, &c) == nil && c.Epoch != nil && c.At != nil {
		b.goodCopy = f
	} else if b.goodCopy == nil || json.Unmarshal(b.goodCopy, &c) != nil {
		return raw
	}
	var r map[string]json.RawMessage
	if json.Unmarshal(raw, &r) != nil {
		return raw
	}
	r["last_copy"] = c.At
	r["last_copy_epoch"], _ = json.Marshal(*c.Epoch)
	out, err := json.Marshal(r)
	if err != nil {
		return raw
	}
	return out
}

// Handler serves GET /backup/<id>.json for the published ids and 404 for anything else.
func (b *Backups) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		id, ok := strings.CutSuffix(name, ".json")
		if r.Method != http.MethodGet || !ok || r.URL.Path != "/backup/"+name {
			http.NotFound(w, r)
			return
		}
		raw, found := b.get(id)
		if !found {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(raw)
	})
}
