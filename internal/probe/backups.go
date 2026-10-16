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
	mu    sync.Mutex
	good  map[string][]byte
}

// NewBackups publishes the given reports.
func NewBackups(reports []BackupReport) *Backups {
	b := &Backups{paths: map[string]string{}, good: map[string][]byte{}}
	for _, r := range reports {
		b.paths[r.ID] = r.Path
	}
	return b
}

// IDs lists the published report ids.
func (b *Backups) IDs() []string {
	var ids []string
	for id := range b.paths {
		ids = append(ids, id)
	}
	return ids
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
		return raw, true
	}
	raw, ok := b.good[id]
	return raw, ok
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
