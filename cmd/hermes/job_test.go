// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"git.rootiest.dev/rootiest/hermes/internal/jobs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJobRunRecordsAndListShows(t *testing.T) {
	st := filepath.Join(t.TempDir(), "state.db")
	if code, _, errs := hermes(t, []string{"job", "run", "--state", st, "caddy-sync", "--", "sh", "-c", "exit 0"}); code != 0 {
		t.Fatalf("a job that succeeds: %d %q", code, errs)
	}
	if code, _, _ := hermes(t, []string{"job", "run", "--state", st, "caddy-sync", "--", "sh", "-c", "exit 3"}); code != 3 {
		t.Errorf("the job's own exit code comes out: %d", code)
	}
	if code, _, _ := hermes(t, []string{"job", "run", "--state", st, "other", "--", "sh", "-c", "exit 0"}); code != 0 {
		t.Fatal(code)
	}
	code, out, errs := hermes(t, []string{"job", "list", "--state", st})
	if code != 0 || !strings.Contains(out, "JOB") || !strings.Contains(out, "caddy-sync") || !strings.Contains(out, "other") {
		t.Fatalf("list: %d %q %q", code, out, errs)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "caddy-sync") && (!strings.Contains(line, " 3 ") || !strings.Contains(line, "UTC")) {
			t.Errorf("the last exit and the last success are shown: %q", line)
		}
	}
}

func TestJobRunStillRunsTheCommandWhenItCannotRecord(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "no", "such", "dir", "state.db")
	os.WriteFile(filepath.Dir(filepath.Dir(filepath.Dir(bad))), nil, 0o600) // a file where a directory is needed: Open fails
	code, _, errs := hermes(t, []string{"job", "run", "--state", bad, "a-job", "--", "sh", "-c", "exit 6"})
	if code != 6 || !strings.Contains(errs, "not recording (the command still runs)") {
		t.Errorf("%d %q", code, errs)
	}
}

func TestJobUsageErrors(t *testing.T) {
	st := filepath.Join(t.TempDir(), "s.db")
	for name, a := range map[string][]string{
		"nothing":            {"job"},
		"unknown":            {"job", "frobnicate"},
		"no separator":       {"job", "run", "--state", st, "a-job", "sh"},
		"no name":            {"job", "run", "--state", st, "--", "sh"},
		"no command":         {"job", "run", "--state", st, "a-job", "--"},
		"two names":          {"job", "run", "--state", st, "a", "b", "--", "sh"},
		"a name with a dash": {"job", "run", "--state", st, "A-Job", "--", "sh"},
	} {
		if code, _, _ := hermes(t, a); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	if code, out, _ := hermes(t, []string{"job", "help"}); code != 0 || !strings.Contains(out, "hermes job run") {
		t.Errorf("help: %d %q", code, out)
	}
	if code, _, errs := hermes(t, []string{"job", "list", "--state", filepath.Join(t.TempDir(), "none.db")}); code != 1 || !strings.Contains(errs, "no job has been seen yet") {
		t.Errorf("list without a database: %d %q", code, errs)
	}
}

func TestJobRunPassesThroughArgumentsAfterTheSeparator(t *testing.T) {
	st := filepath.Join(t.TempDir(), "s.db")
	// Flags after -- belong to the command, even ones that look like ours.
	if code, _, errs := hermes(t, []string{"job", "run", "--state", st, "a-job", "--", "sh", "-c", `[ "$1" = "--state" ] && [ "$2" = "x" ]`, "sh", "--state", "x"}); code != 0 {
		t.Errorf("%d %q", code, errs)
	}
}

func TestAPausedJobDoesNotRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	st := filepath.Join(home, "state.db")
	marker := filepath.Join(home, "ran")
	if err := jobs.Pause(jobs.PauseDir(dataDir()), "standby-snapshot", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	code, _, errs := hermes(t, []string{"job", "run", "--state", st, "standby-snapshot", "--", "sh", "-c", "touch " + marker + "; exit 3"})
	if _, err := os.Stat(marker); code != 0 || err == nil || !strings.Contains(errs, "paused until") {
		t.Errorf("paused: exit %d, ran %v, %q", code, err == nil, errs)
	}
	if code, _, _ := hermes(t, []string{"job", "run", "--state", st, "standby-pull", "--", "sh", "-c", "exit 3"}); code != 3 {
		t.Errorf("another job runs: %d", code)
	}
}
