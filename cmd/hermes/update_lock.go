// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
)

// updateLockName is the file in Hermes's data folder an applying update run holds a lock on, from its first check to its end: the command, a
// group's home update, the scheduled task and a pair's copy alike. A plan that says running while nobody holds the lock is one a crash
// interrupted, so an update is carried on only under it.
const updateLockName = "update.lock"

func updateLockPath() string { return filepath.Join(dataDir(), updateLockName) }

// updateLockWait bridges another process that only looks whether the lock is free (interruptedUpdates).
const updateLockWait = time.Second

var errUpdateBusy = errors.New("another update runs on this host")

type updateLockKey struct{}

// holdUpdates takes the update lock at path for the run whose context it returns, waiting up to wait: errUpdateBusy while another run holds it. A
// ctx that comes from a run that holds it (a pair's lead asks its own copy, an update of all services runs each group's) holds it already.
func holdUpdates(ctx context.Context, path string, wait time.Duration) (context.Context, func(), error) {
	if held, _ := ctx.Value(updateLockKey{}).(string); held == path {
		return ctx, func() {}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return ctx, nil, err
	}
	release, err := lockFile(path, wait)
	if errors.Is(err, failover.ErrLockBusy) {
		return ctx, nil, errUpdateBusy
	}
	if err != nil {
		return ctx, nil, fmt.Errorf("the update lock: %w", err)
	}
	return context.WithValue(ctx, updateLockKey{}, path), release, nil
}

// holdOrSay is holdUpdates for a run that says why it cannot start, on stderr and in its report; false then.
func holdOrSay(ctx context.Context, what string, stderr io.Writer) (context.Context, func(), bool) {
	held, release, err := holdUpdates(ctx, updateLockPath(), updateLockWait)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s: not now: %v\n", what, err)
		reportOf(ctx).note(fmt.Sprintf("%s: not now: %v", what, err))
		return ctx, nil, false
	}
	return held, release, true
}
