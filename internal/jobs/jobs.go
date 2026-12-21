// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package jobs lets Hermes see the cron jobs that stay bash (docs/rollout/tasks-and-icons.md, M2d). A crontab line is wrapped, `hermes job run <name> -- <command>`: the command
// runs unchanged, with its input, output and exit code passed through, and the wrapper records when it started and finished and how it exited.
//
// The wrapper must never make a job worse. Whatever goes wrong with the recording (no state database, a read-only disk, a locked file) is a warning on
// stderr, and the command has already run and exits with its own code.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// NameRE is what a job's name may look like (the same rule as manifest names).
var NameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Recorder is where a run is written: *state.DB.
type Recorder interface {
	RecordJob(ctx context.Context, name string, started, finished time.Time, exit int) error
}

var _ Recorder = (*state.DB)(nil)

// Run runs argv as the job name and returns the exit code the command had: its own, 128 plus the signal if a signal ended it, 127 if it was not found,
// 126 if it could not be started. rec may be nil (nothing is recorded). stdin, stdout and stderr are given to the command as they are.
func Run(ctx context.Context, rec Recorder, name string, argv []string, stdin io.Reader, stdout, stderr io.Writer, now func() time.Time) int {
	if now == nil {
		now = time.Now
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr

	started := now()
	exit := 0
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "hermes job %s: %v\n", name, err)
		switch {
		case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
			exit = 127
		default:
			exit = 126
		}
	} else {
		// A signal sent to the wrapper (cron's timeout, a kill) goes to the command, as if the wrapper were not there.
		sigs := make(chan os.Signal, 4)
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		done := make(chan struct{})
		go func() {
			for {
				select {
				case s := <-sigs:
					_ = cmd.Process.Signal(s)
				case <-done:
					return
				}
			}
		}()
		err := cmd.Wait()
		close(done)
		signal.Stop(sigs)
		exit = exitCode(err)
	}
	finished := now()

	if rec != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := rec.RecordJob(rctx, name, started, finished, exit); err != nil {
			fmt.Fprintf(stderr, "hermes job %s: the run was not recorded (the command itself ran): %v\n", name, err)
		}
	}
	return exit
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 1
}
