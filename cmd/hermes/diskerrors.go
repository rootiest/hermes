// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/probe"
)

const (
	// diskErrorsEvery is how often the daemon reads the disks' error counters.
	diskErrorsEvery = 10 * time.Minute
	// diskErrorsShown is how long new errors stay on /problems: the counters never go down by themselves.
	diskErrorsShown = 24 * time.Hour
)

// diskErrorsKnown is what diskErrorsWatch keeps in a file of its own beside the state database.
type diskErrorsKnown struct {
	Counts map[string]uint64 `json:"counts"`        // as last told, or as first seen
	New    []string          `json:"new,omitempty"` // the last errors told
	At     time.Time         `json:"at,omitzero"`   // when they were
}

// diskErrorsWatch says when a disk of this host has new errors, while it still works: one warning, and a line on /problems for a day. The counts found at
// the first start are taken as known.
type diskErrorsWatch struct {
	host  string // as a person calls it
	file  string
	read  func() map[string]uint64
	send  func(ctx context.Context, title, body string) error // nil: this host has nothing to notify with
	now   func() time.Time
	known diskErrorsKnown // check's own, but for New and At
	mu    sync.Mutex      // New and At, which Problems reads
}

func (w *diskErrorsWatch) check(ctx context.Context) {
	counts := w.read()
	if w.known.Counts == nil {
		b, err := os.ReadFile(w.file)
		if err == nil {
			w.mu.Lock()
			err = json.Unmarshal(b, &w.known)
			w.mu.Unlock()
		}
		if err != nil || w.known.Counts == nil {
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("hermes: the known disk errors cannot be read, the counts of now are taken as known: %v", err)
			}
			w.known.Counts = counts
			w.save()
			return
		}
	}
	var grown []string
	changed := false
	for name, n := range counts {
		old := w.known.Counts[name]
		if n > old {
			grown = append(grown, fmt.Sprintf("%s: %d new, %d in all", name, n-old, n))
		}
		changed = changed || n != old
	}
	if !changed {
		return
	}
	if len(grown) > 0 {
		sort.Strings(grown)
		log.Printf("hermes: new disk errors: %s", strings.Join(grown, "; "))
		if w.send != nil {
			err := w.send(ctx, w.host+"'s disk has new errors", fmt.Sprintf("The kernel counted new errors on %s:\n\n- %s\n\nFiles there may be damaged, and the disk or "+
				"the memory may be failing. `sudo dmesg` says which files, and a scrub finds the rest on btrfs.", w.host, strings.Join(grown, "\n- ")))
			if err != nil {
				log.Printf("hermes: telling about new disk errors (tried again in %s): %v", diskErrorsEvery, err)
				return
			}
		}
		w.mu.Lock()
		w.known.New, w.known.At = grown, w.now()
		w.mu.Unlock()
	}
	// a disk that is not mounted now keeps its count: it is not new when it is back
	for name, n := range counts {
		w.known.Counts[name] = n
	}
	w.save()
}

// save writes the file whole or not at all. Failing is only logged: the counts are still known until the next start.
func (w *diskErrorsWatch) save() {
	b, err := json.Marshal(w.known)
	if err == nil {
		tmp := w.file + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, w.file)
		}
	}
	if err != nil {
		log.Printf("hermes: the known disk errors cannot be saved: %v", err)
	}
}

// Problems is a line for each new error of the last day.
func (w *diskErrorsWatch) Problems(context.Context) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.now().Sub(w.known.At) > diskErrorsShown {
		return nil
	}
	var out []string
	for _, l := range w.known.New {
		out = append(out, "disk errors on "+l)
	}
	return out
}

// startDiskErrorsWatch reads the counters until ctx ends, and returns the lines for /problems.
func startDiskErrorsWatch(ctx context.Context, m *manifest.Manifest, self, home string) func(context.Context) []string {
	w := &diskErrorsWatch{host: nicknameOf(m, self), file: filepath.Join(dataDir(), "disk-errors.json"), read: func() map[string]uint64 { return probe.DiskErrors("/sys") },
		send: disklessSender(m, self, home, manifest.SeverityWarn), now: time.Now}
	go func() {
		t := time.NewTicker(diskErrorsEvery)
		defer t.Stop()
		for {
			w.check(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return w.Problems
}
