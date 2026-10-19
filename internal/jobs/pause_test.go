// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package jobs

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPauses(t *testing.T) {
	dir := PauseDir(t.TempDir())
	now := time.Date(2026, 10, 19, 8, 0, 0, 0, time.UTC)
	if _, ok := Paused(dir, "standby-snapshot", now); ok {
		t.Error("nothing paused yet")
	}
	if err := Pause(dir, "standby-snapshot", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if until, ok := Paused(dir, "standby-snapshot", now.Add(59*time.Minute)); !ok || !until.Equal(now.Add(time.Hour)) {
		t.Errorf("paused: %v %v", until, ok)
	}
	if _, ok := Paused(dir, "standby-snapshot", now.Add(time.Hour)); ok {
		t.Error("a pause ends by itself")
	}
	if _, ok := Paused(dir, "standby-pull", now); ok {
		t.Error("another job is not paused")
	}
	if err := Resume(dir, "standby-snapshot"); err != nil {
		t.Fatal(err)
	}
	if _, ok := Paused(dir, "standby-snapshot", now); ok {
		t.Error("resumed")
	}
	if err := Resume(dir, "standby-snapshot"); err != nil {
		t.Errorf("resuming twice is fine: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "broken"), []byte("soon"), 0o600)
	if _, ok := Paused(dir, "broken", now); ok {
		t.Error("a broken pause never holds a job")
	}
	if err := Pause(dir, "../x", now); err == nil {
		t.Error("a name must be a job name")
	}
}
