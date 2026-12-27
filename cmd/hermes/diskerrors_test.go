// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewDiskErrorsAreToldOnce(t *testing.T) {
	const name = "btrfs c4f20c13 device 1: corruption errors"
	counts := map[string]uint64{name: 68}
	var sent []string
	var fail error
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	file := filepath.Join(t.TempDir(), "disk-errors.json")
	start := func() *diskErrorsWatch {
		return &diskErrorsWatch{host: "Hestia", file: file, read: func() map[string]uint64 { return maps.Clone(counts) }, now: func() time.Time { return now },
			send: func(_ context.Context, title, body string) error {
				if fail == nil {
					sent = append(sent, title+"\n"+body)
				}
				return fail
			}}
	}
	w := start()
	check := func(wantSent int, wantLine string) {
		t.Helper()
		w.check(t.Context())
		if len(sent) != wantSent {
			t.Errorf("%d messages, want %d: %q", len(sent), wantSent, sent)
		}
		if got := strings.Join(w.Problems(t.Context()), "\n"); got != wantLine {
			t.Errorf("/problems: %q, want %q", got, wantLine)
		}
		now = now.Add(diskErrorsEvery)
	}
	check(0, "") // the errors of the first start are known
	check(0, "")
	w = start() // and stay known over a restart
	check(0, "")

	counts[name], fail = 70, errors.New("no network")
	check(0, "") // tried again until it is taken, then not said again
	fail = nil
	line := "disk errors on " + name + ": 2 new, 70 in all"
	check(1, line)
	check(1, line)
	if !strings.HasPrefix(sent[0], "Hestia's disk has new errors\n") || !strings.Contains(sent[0], "\n- "+name+": 2 new, 70 in all\n") {
		t.Errorf("%q", sent[0])
	}
	w = start()
	check(1, line) // still shown after a restart
	now = now.Add(diskErrorsShown)
	check(1, "")

	delete(counts, name) // not mounted, then back
	check(1, "")
	counts[name] = 70
	check(1, "")
	counts[name] = 0 // reset with btrfs device stats --reset
	check(1, "")
	counts["ext4 sdb1: errors"] = 1 // a disk seen for the first time, with errors
	check(2, "disk errors on ext4 sdb1: errors: 1 new, 1 in all")
	w.send = nil // a host with nothing to notify with still says it on /problems
	counts[name] = 1
	check(2, "disk errors on "+name+": 1 new, 1 in all")
}
