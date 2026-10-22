// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestOneHoldsTheLockAndTheOtherWaitsOrGivesUp(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".watch.lock")
	release, err := lockFile(p, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockFile(p, 0); !errors.Is(err, failover.ErrLockBusy) {
		t.Fatalf("a held lock is busy at once with no wait: %v", err)
	}
	start := time.Now()
	if _, err := lockFile(p, 300*time.Millisecond); !errors.Is(err, failover.ErrLockBusy) || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("and after the wait: %v in %v", err, time.Since(start))
	}
	go func() { time.Sleep(200 * time.Millisecond); release() }()
	r2, err := lockFile(p, 3*time.Second)
	if err != nil {
		t.Fatalf("a lock let go while waiting is taken: %v", err)
	}
	r2()
}

func TestWhatAHostMayTakeOver(t *testing.T) {
	y := strings.Replace(shadowManifest, "b: {home: heracles, backups: [atlas]}",
		"b: {home: heracles, backups: [atlas], check: {url: https://status.example.dev/healthz, pool: c5b93953785a240c953572b533e77c92}, watcher: {script: docker/failover/watch-rev.sh}}", 1)
	y = strings.Replace(y, "check: {url: https://git.example.dev/", "watcher: {script: docker/failover/watch-fwd.sh, lock: .watch-fwd.lock}, check: {url: https://git.example.dev/", 1)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	h, err := handoverFor(m, "b", "atlas", home, nil)
	if err != nil {
		t.Fatalf("group b is decided and run from Atlas: %v", err)
	}
	if h.Script != filepath.Join(home, "docker/failover/watch-rev.sh") || h.Dir != filepath.Join(home, "docker/failover") || h.LockName != ".watch.lock" ||
		h.Marker != filepath.Join(home, "m-rev") {
		t.Errorf("the watcher's script, directory, lock and the group's marker: %+v", h)
	}
	if h, err = handoverFor(m, "a", "heracles", home, nil); err != nil || h.LockName != ".watch-fwd.lock" {
		t.Errorf("group a on Heracles takes watch-fwd.sh's own lock: %v %+v", err, h)
	}
	for name, c := range map[string]struct{ group, self, want string }{
		"another host's group": {"b", "heracles", "is decided by atlas"},
		"no such group":        {"zz", "atlas", "no failover group"},
	} {
		if _, err := handoverFor(m, c.group, c.self, home, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	m.FailoverGroups["b"] = func() manifest.FailoverGroup { g := m.FailoverGroups["b"]; g.Watcher = nil; return g }()
	if _, err := handoverFor(m, "b", "atlas", home, nil); err == nil || !strings.Contains(err.Error(), "names no bash watcher") {
		t.Errorf("a group with no watcher has nothing to take over from: %v", err)
	}
}
