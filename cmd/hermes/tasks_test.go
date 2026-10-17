// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tasksRig is a temporary home with a manifest whose host "a" runs selftest in the given mode.
func tasksRig(t *testing.T, mode string) (args func(sub string, more ...string) []string, home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	mf := filepath.Join(home, "m.yaml")
	y := "version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness, maintenance: {selftest: {mode: " + mode + ", schedule: \"every 1h\"}}}\n  b: {tailnet: 100.64.0.2, role: worker}\nservices: {}\n"
	if err := os.WriteFile(mf, []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}
	return func(sub string, more ...string) []string {
		return append([]string{"tasks", sub, "--manifest", mf, "--host", "a"}, more...)
	}, home
}

func hermes(t *testing.T, args []string) (code int, out, errs string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(args, &o, &e)
	return code, o.String(), e.String()
}

func TestTasksListPlanRunHistoryShow(t *testing.T) {
	args, _ := tasksRig(t, "on")

	code, out, errs := hermes(t, args("list"))
	if code != 0 || !strings.Contains(out, "selftest") || !strings.Contains(out, "never") || strings.Contains(out, "KILL SWITCH") {
		t.Fatalf("list: %d %q %q", code, out, errs)
	}
	code, out, _ = hermes(t, args("plan", "selftest"))
	if code != 0 || !strings.Contains(out, "selftest: 0 objects") || !strings.Contains(out, "nothing to do") {
		t.Errorf("plan: %d %q", code, out)
	}
	code, out, _ = hermes(t, args("history"))
	if code != 0 || strings.Contains(out, "selftest") {
		t.Errorf("planning records nothing: %q", out)
	}

	code, out, errs = hermes(t, args("run", "selftest"))
	if code != 0 || !strings.Contains(out, "run 1: selftest ok") || !strings.Contains(out, "dry-run") {
		t.Errorf("a run without --apply is a recorded dry-run even for an 'on' task: %d %q %q", code, out, errs)
	}
	code, out, _ = hermes(t, args("run", "selftest", "--apply"))
	if code != 0 || !strings.Contains(out, "run 2:") || !strings.Contains(out, "on: 0 objects") {
		t.Errorf("--apply: %d %q", code, out)
	}
	code, out, _ = hermes(t, args("history"))
	if !strings.Contains(out, "(by hand)") || !strings.Contains(out, "selftest") || strings.Count(out, "\n") != 3 {
		t.Errorf("history: %q", out)
	}
	code, out, _ = hermes(t, args("show", "2"))
	if code != 0 || !strings.Contains(out, "run 2:") || !strings.Contains(out, "applied true") {
		t.Errorf("show: %d %q", code, out)
	}
	if code, _, errs = hermes(t, args("show", "99")); code != 1 || !strings.Contains(errs, "no run 99") {
		t.Errorf("show unknown: %d %q", code, errs)
	}
	if code, _, errs = hermes(t, args("show", "x")); code != 2 {
		t.Errorf("show a non-number: %d %q", code, errs)
	}
	if _, out, _ = hermes(t, args("list")); !strings.Contains(out, "ok ") || strings.Contains(out, "never") {
		t.Errorf("list shows the last run: %q", out)
	}
}

func TestTasksKillSwitchRefusesApplyAndShowsInList(t *testing.T) {
	args, home := tasksRig(t, "on")
	os.MkdirAll(filepath.Join(home, ".config", "hermes"), 0o700)
	os.WriteFile(filepath.Join(home, ".config", "hermes", "tasks.off"), nil, 0o600)

	code, _, errs := hermes(t, args("run", "selftest", "--apply"))
	if code != 1 || !strings.Contains(errs, "kill switch is on") {
		t.Errorf("--apply under the switch: %d %q", code, errs)
	}
	_, out, _ := hermes(t, args("list"))
	if !strings.Contains(out, "KILL SWITCH ON") || !strings.Contains(out, "on  dry-run") && !strings.Contains(out, "dry-run") {
		t.Errorf("list: %q", out)
	}
	if code, out, _ = hermes(t, args("run", "selftest")); code != 0 || !strings.Contains(out, "dry-run") {
		t.Errorf("a plain run still works under the switch: %d %q", code, out)
	}
}

func TestTasksOffAndUnknown(t *testing.T) {
	args, _ := tasksRig(t, "off")
	if code, _, errs := hermes(t, args("run", "selftest")); code != 1 || !strings.Contains(errs, "off on this host") {
		t.Errorf("off: %d %q", code, errs)
	}
	if code, out, _ := hermes(t, args("plan", "selftest")); code != 0 || !strings.Contains(out, "0 objects") {
		t.Errorf("an off task can still be planned: %d %q", code, out)
	}
	if code, _, errs := hermes(t, args("plan", "nope")); code != 1 || !strings.Contains(errs, "no such task") {
		t.Errorf("unknown: %d %q", code, errs)
	}
}

func TestTasksUsageErrors(t *testing.T) {
	args, _ := tasksRig(t, "on")
	for name, a := range map[string][]string{
		"no subcommand":     {"tasks"},
		"unknown":           {"tasks", "frobnicate"},
		"plan needs a task": args("plan"),
		"run extra args":    args("run", "selftest", "extra"),
	} {
		if code, _, _ := hermes(t, a); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	if code, out, _ := hermes(t, []string{"tasks", "help"}); code != 0 || !strings.Contains(out, "hermes tasks") {
		t.Errorf("help: %d %q", code, out)
	}
}

func TestTasksOnAHostWithoutTasks(t *testing.T) {
	args, _ := tasksRig(t, "on")
	a := args("list")
	a[len(a)-1] = "b" // --host b has no maintenance block
	if code, _, errs := hermes(t, a); code != 1 || !strings.Contains(errs, "no maintenance tasks") {
		t.Errorf("%d %q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".local", "share", "hermes", "state.db")); err == nil {
		t.Error("no state database is created for a host without tasks")
	}
}

func TestTasksFlagsWorkOnEitherSideOfTheTask(t *testing.T) {
	// A trailing --apply must never be silently ignored: that is the flag that makes a task change something.
	args, _ := tasksRig(t, "dry-run")
	for _, a := range [][]string{args("run", "selftest", "--apply"), args("run", "--apply", "selftest")} {
		code, out, errs := hermes(t, a)
		if code != 0 || !strings.Contains(out, "on: 0 objects") {
			t.Errorf("%v: %d %q %q", a[len(a)-2:], code, out, errs)
		}
	}
}
