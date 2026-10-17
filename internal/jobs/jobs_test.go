// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package jobs

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var bg = context.Background()

type rec struct {
	mu    sync.Mutex
	calls []call
	fail  error
}

type call struct {
	name              string
	started, finished time.Time
	exit              int
}

func (r *rec) RecordJob(_ context.Context, name string, s, f time.Time, exit int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call{name, s, f, exit})
	return r.fail
}

func run(t *testing.T, r Recorder, argv ...string) (exit int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	exit = Run(bg, r, "a-job", argv, strings.NewReader("stdin text"), &o, &e, nil)
	return exit, o.String(), e.String()
}

func TestExitCodesOutputAndInputPassThrough(t *testing.T) {
	r := &rec{}
	for _, want := range []int{0, 1, 3, 42, 255} {
		exit, _, _ := run(t, r, "sh", "-c", "exit "+itoa(want))
		if exit != want {
			t.Errorf("exit %d came out as %d", want, exit)
		}
	}
	exit, out, errs := run(t, r, "sh", "-c", "echo to-out; echo to-err >&2; cat; exit 7")
	if exit != 7 || out != "to-out\nstdin text" || errs != "to-err\n" {
		t.Errorf("output and input pass through: %d %q %q", exit, out, errs)
	}
	// Arguments reach the command untouched, spaces and all.
	if _, out, _ := run(t, r, "sh", "-c", `printf '[%s]' "$1" "$2"`, "sh", "two words", "$HOME"); out != "[two words][$HOME]" {
		t.Errorf("arguments: %q", out)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func TestEveryRunIsRecordedWithItsExitCodeAndTimes(t *testing.T) {
	r := &rec{}
	t0 := time.Date(2026, 10, 17, 4, 0, 0, 0, time.UTC)
	tick := t0
	now := func() time.Time { tick = tick.Add(2 * time.Second); return tick }
	var o, e bytes.Buffer
	if exit := Run(bg, r, "caddy-sync", []string{"sh", "-c", "exit 9"}, nil, &o, &e, now); exit != 9 {
		t.Fatalf("exit %d", exit)
	}
	if len(r.calls) != 1 {
		t.Fatalf("calls: %+v", r.calls)
	}
	c := r.calls[0]
	if c.name != "caddy-sync" || c.exit != 9 || !c.started.Equal(t0.Add(2*time.Second)) || !c.finished.Equal(t0.Add(4*time.Second)) {
		t.Errorf("%+v", c)
	}
}

func TestACommandThatCannotRunIsAFailureLikeInAShell(t *testing.T) {
	r := &rec{}
	exit, _, errs := run(t, r, "/no/such/command")
	if exit != 127 || !strings.Contains(errs, "hermes job a-job") || len(r.calls) != 1 || r.calls[0].exit != 127 {
		t.Errorf("not found: %d %q %+v", exit, errs, r.calls)
	}
	dir := t.TempDir()
	if exit, _, _ = run(t, r, dir); exit != 126 || r.calls[1].exit != 126 { // a directory cannot be executed
		t.Errorf("cannot execute: %d %+v", exit, r.calls)
	}
}

func TestRecordingNeverChangesTheJobsOutcome(t *testing.T) {
	// A recorder that fails, and no recorder at all: the command ran, the exit code is its own, and the warning is on stderr.
	r := &rec{fail: errors.New("read-only file system")}
	exit, _, errs := run(t, r, "sh", "-c", "exit 0")
	if exit != 0 || !strings.Contains(errs, "was not recorded (the command itself ran)") || !strings.Contains(errs, "read-only file system") {
		t.Errorf("a recorder that fails: %d %q", exit, errs)
	}
	if exit, _, _ = run(t, r, "sh", "-c", "exit 4"); exit != 4 {
		t.Errorf("a failing job still fails with its own code: %d", exit)
	}
	if exit, out, errs := run(t, nil, "sh", "-c", "echo hi"); exit != 0 || out != "hi\n" || errs != "" {
		t.Errorf("no recorder: %d %q %q", exit, out, errs)
	}
}

func TestASignalReachesTheCommandAndShowsInTheExitCode(t *testing.T) {
	r := &rec{}
	done := make(chan int, 1)
	go func() {
		var o, e bytes.Buffer
		done <- Run(bg, r, "slow", []string{"sh", "-c", "trap 'kill $!; exit 11' TERM; sleep 30 & wait"}, nil, &o, &e, nil)
	}()
	time.Sleep(300 * time.Millisecond)
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil { // delivered to the wrapper, which forwards it
		t.Fatal(err)
	}
	select {
	case exit := <-done:
		if exit != 11 {
			t.Errorf("the command handled SIGTERM and exited 11, got %d", exit)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the signal was not forwarded to the command")
	}
	if len(r.calls) != 1 || r.calls[0].exit != 11 {
		t.Errorf("recorded: %+v", r.calls)
	}
	// A command that is killed by a signal reports 128 plus the signal, as a shell would.
	if exit, _, _ := run(t, r, "sh", "-c", "kill -9 $$"); exit != 128+9 {
		t.Errorf("killed: %d", exit)
	}
}

func TestRealStateDatabase(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var o, e bytes.Buffer
	Run(bg, db, "caddy-sync", []string{"sh", "-c", "exit 0"}, nil, &o, &e, nil)
	Run(bg, db, "caddy-sync", []string{"sh", "-c", "exit 2"}, nil, &o, &e, nil)
	j, err := db.Job(bg, "caddy-sync")
	if err != nil || j == nil || j.Runs != 2 || j.LastExit != 2 || j.LastOK.IsZero() {
		t.Errorf("%+v %v", j, err)
	}
}

func TestNameRule(t *testing.T) {
	for _, ok := range []string{"caddy-sync", "restic", "a1"} {
		if !NameRE.MatchString(ok) {
			t.Errorf("%q should be a job name", ok)
		}
	}
	for _, bad := range []string{"", "Caddy", "1job", "a b", "a_b", "a/b", "--", "x;rm"} {
		if NameRE.MatchString(bad) {
			t.Errorf("%q must not be a job name", bad)
		}
	}
}
