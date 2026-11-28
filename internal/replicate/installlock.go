// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// errInstallBusy is another process installing the same service's copies here.
var errInstallBusy = errors.New("another install of this service runs here")

// installLock takes the service's install lock, shared by every process on the host (the daemon, a sync by hand, a move): two installs into the
// same standby never overlap, and one that waits sees what the other left (found in review, 2026-10-24: a scheduled install that began before a
// move set its marker could land after the move's last copy). wait 0 tries once (errInstallBusy when held); otherwise it waits up to wait.
func (f *Fallback) installLock(ctx context.Context, service string, wait time.Duration) (func(), error) {
	return lockInstall(ctx, f.Dir, service, wait)
}

// lockInstall is installLock for the replica folder root (a fallback's Dir), for a process that has no Fallback (a pair update's hold).
func lockInstall(ctx context.Context, root, service string, wait time.Duration) (func(), error) {
	dir := filepath.Join(root, service)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	fh, err := os.OpenFile(filepath.Join(dir, ".install.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(fh.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { syscall.Flock(int(fh.Fd()), syscall.LOCK_UN); fh.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			fh.Close()
			return nil, fmt.Errorf("the install lock: %w", err)
		}
		if wait == 0 || time.Now().After(deadline) {
			fh.Close()
			return nil, errInstallBusy
		}
		select {
		case <-ctx.Done():
			fh.Close()
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
