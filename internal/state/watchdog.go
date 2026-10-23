// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Lost lists the files of the database at path (the database itself, its -wal, -shm and -journal) that the process owning fdDir (/proc/self/fd) holds
// open although they are no longer on disk. A process in that state keeps working, but what it writes goes to a file nobody else can read and that is
// gone when it exits: the 2026-10-23 loss on Heracles, when the WAL was deleted under the daemon and the plan, events and notifications of a failback
// stopped reaching state.db with no error anywhere. The names are sorted, each once.
func Lost(fdDir, path string) ([]string, error) {
	ents, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real // /proc names the file by its real directory
	}
	base := filepath.Base(path)
	want := map[string]bool{}
	for _, ext := range []string{"", "-wal", "-shm", "-journal"} {
		want[filepath.Join(dir, base+ext)] = true
	}
	seen := map[string]bool{}
	for _, e := range ents {
		target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if err != nil { // a descriptor closed since the listing
			continue
		}
		name, gone := strings.CutSuffix(target, " (deleted)")
		if gone && want[name] {
			seen[filepath.Base(name)] = true
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// Watchdog looks for the daemon's state database having lost its files (Lost) and says so once, then stops: a process in that state must restart, and a
// clean shutdown writes what it holds back into the database file.
type Watchdog struct {
	Path  string
	FdDir string        // default /proc/self/fd
	Every time.Duration // default one minute
	// OnLost is called once, with the files, when they are found.
	OnLost func(files []string)
	Logf   func(string, ...any)
}

// WatchdogEvery is how often the daemon looks.
const WatchdogEvery = time.Minute

// Run looks every Every until ctx ends or something is found.
func (w *Watchdog) Run(ctx context.Context) {
	fd, every := w.FdDir, w.Every
	if fd == "" {
		fd = "/proc/self/fd"
	}
	if every <= 0 {
		every = WatchdogEvery
	}
	failing := false
	for {
		files, err := Lost(fd, w.Path)
		switch {
		case err != nil && !failing:
			failing = true
			if w.Logf != nil {
				w.Logf("state: the watchdog cannot look at %s: %v", fd, err)
			}
		case err == nil:
			failing = false
		}
		if len(files) > 0 {
			if w.OnLost != nil {
				w.OnLost(files)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
