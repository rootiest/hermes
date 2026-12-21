// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A job can be paused while something else has its data (a failback moving it, docs/rollout/failover.md M4d): `hermes job run` then does not run the command
// and exits 0. A pause is a file holding the time it ends, so one that is never lifted ends by itself.

// PauseDir is where pauses are kept, under Hermes's data directory.
func PauseDir(dataDir string) string { return filepath.Join(dataDir, "paused-jobs") }

// Pause pauses the job until the given time.
func Pause(dir, name string, until time.Time) error {
	if !NameRE.MatchString(name) {
		return fmt.Errorf("not a job name: %q", name)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p+".new", []byte(until.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(p+".new", p)
}

// Resume lifts the job's pause; it is not an error if there is none.
func Resume(dir, name string) error {
	if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Paused says whether the job is paused now, and until when. A pause that has ended, or that cannot be read, does not pause it: a job is never
// held by a broken file.
func Paused(dir, name string, now time.Time) (time.Time, bool) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return time.Time{}, false
	}
	until, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if err != nil || !now.Before(until) {
		return time.Time{}, false
	}
	return until, true
}
