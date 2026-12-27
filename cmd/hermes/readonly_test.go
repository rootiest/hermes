// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestAFileSystemThatTurnsReadOnlyIsToldOnce(t *testing.T) {
	ro := map[string]bool{}
	var sent []string
	var fail error
	now := time.Date(2026, 12, 10, 13, 20, 0, 0, time.UTC)
	w := &readOnlyWatch{host: "Hestia", paths: []string{"/", "/data"}, readOnly: func(p string) bool { return ro[p] }, now: func() time.Time { return now },
		send: func(_ context.Context, title, body string) error {
			if fail == nil {
				sent = append(sent, title+"\n"+body)
			}
			return fail
		}}
	check := func(wantSent int, wantLine string) {
		t.Helper()
		w.check(t.Context())
		if len(sent) != wantSent {
			t.Errorf("%d messages, want %d: %q", len(sent), wantSent, sent)
		}
		if got := strings.Join(w.Problems(t.Context()), "\n"); got != wantLine {
			t.Errorf("/problems: %q, want %q", got, wantLine)
		}
		now = now.Add(time.Minute)
	}
	check(0, "")
	ro["/"], fail = true, errors.New("no network")
	line := "filesystem / read-only since 2026-12-10 13:21 UTC: nothing on it can be saved"
	check(0, line)
	fail = nil // tried again until it is taken, then not said again
	check(1, line)
	check(1, line)
	if !strings.HasPrefix(sent[0], "Hestia's disk is read-only\nThe file system of / on Hestia takes no more writes (seen 2026-12-10 13:21 UTC)") {
		t.Errorf("%q", sent[0])
	}
	ro["/"] = false
	check(1, "")
	ro["/data"] = true
	check(2, "filesystem /data read-only since 2026-12-10 13:25 UTC: nothing on it can be saved")
	w.send = nil // a host with nothing to notify with still says it on /problems
	ro["/data"] = false
	check(2, "")
	ro["/data"] = true
	check(2, "filesystem /data read-only since 2026-12-10 13:27 UTC: nothing on it can be saved")
}

// The message gets out when the state database cannot be opened and the secrets can no longer be read.
func TestTheReadOnlyMessageNeedsNoDisk(t *testing.T) {
	r := newNotifyRig(t)
	m, err := manifest.Load(r.manifest)
	if err != nil {
		t.Fatal(err)
	}
	send := disklessSender(m, "h1", r.home, manifest.SeverityCritical)
	if err := os.WriteFile(filepath.Join(r.home, ".local"), nil, 0o600); err != nil { // where the state folder would be made
		t.Fatal(err)
	}
	if e, _, closeFn := startNotify(t.Context(), m, "h1", r.home); e != nil {
		closeFn()
		t.Fatal("the usual engine needs its state database")
	}
	os.Remove(filepath.Join(r.home, ".config/hermes/notify-secrets.yaml"))
	if err := send(t.Context(), "h1's disk is read-only", "why"); err != nil || len(r.got) != 1 {
		t.Fatalf("%d messages, %v", len(r.got), err)
	}
	if h := r.got[0]; h.Get("Authorization") != "Bearer tk_the_token_value" || !strings.Contains(h.Get("Priority"), "5") && !strings.Contains(h.Get("Priority"), "urgent") {
		t.Errorf("critical, with the token read at the start: priority %q", h.Get("Priority"))
	}
	r.status = 500
	if err := send(t.Context(), "t", "b"); err == nil {
		t.Error("not taken is an error, so that it is tried again")
	}
	if disklessSender(&manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {}}}, "h1", r.home, manifest.SeverityCritical) != nil {
		t.Error("a host with nothing to notify with")
	}
}
