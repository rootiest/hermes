// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A hold stops this host's installs of one service's standby copies for a while (hermes #310): the copies of a live pair are being updated
// together, and an install now would stop and start the copy here in the middle of its update. It is a file beside the service's install lock,
// so every process on the host sees it (the daemon's scheduled installs, a sync by hand, a move), and it ends by itself at its until time: a
// pair update that dies leaves no hold for ever.

// HoldPath is the file of a service's hold under the replica folder (dir is the fallback's Dir, ~/.local/share/hermes/replicas).
func HoldPath(dir, service string) string { return filepath.Join(dir, service, ".update-hold") }

// SetHold holds the service's installs here until until, for why (one line: what holds it).
func SetHold(dir, service, why string, until time.Time) error {
	p := HoldPath(dir, service)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	why = strings.Join(strings.Fields(why), " ")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(until.UTC().Format(time.RFC3339)+"\n"+why+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Held says whether the service's installs are held here now, and by what. A hold past its until time, or one that cannot be read, holds
// nothing: a broken file must not stop the replica for ever.
func Held(dir, service string, now time.Time) (string, bool) {
	f, err := os.Open(HoldPath(dir, service))
	if err != nil {
		return "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var lines []string
	for sc.Scan() && len(lines) < 2 {
		lines = append(lines, sc.Text())
	}
	if len(lines) == 0 {
		return "", false
	}
	until, err := time.Parse(time.RFC3339, strings.TrimSpace(lines[0]))
	if err != nil || !now.Before(until) {
		return "", false
	}
	why := "held"
	if len(lines) > 1 && strings.TrimSpace(lines[1]) != "" {
		why = strings.TrimSpace(lines[1])
	}
	return fmt.Sprintf("%s (until %s)", why, until.UTC().Format("15:04 UTC")), true
}

// ClearHold ends the service's hold here (none is fine).
func ClearHold(dir, service string) error {
	if err := os.Remove(HoldPath(dir, service)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// WaitInstalls waits, up to wait, for an install of the service that runs here now to end: it takes the service's install lock and gives it back
// at once. Set the hold first: an install that starts after it sees the hold under the lock and installs nothing.
func WaitInstalls(ctx context.Context, dir, service string, wait time.Duration) error {
	unlock, err := lockInstall(ctx, dir, service, wait)
	if err != nil {
		return err
	}
	unlock()
	return nil
}

// WaitAllInstalls is WaitInstalls for several services with one limit for them all: a promotion's, once the promoted marker is set (an install that
// starts after it sees it). The error names the services whose install still runs.
func WaitAllInstalls(ctx context.Context, dir string, services []string, wait time.Duration) error {
	end := time.Now().Add(wait)
	var errs []error
	for _, id := range services {
		if err := WaitInstalls(ctx, dir, id, max(0, time.Until(end))); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}
