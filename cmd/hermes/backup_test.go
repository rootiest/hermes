// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestBackupJobFollowsThePlacement(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	mp := filepath.Join(dir, "manifest.yaml")
	os.WriteFile(mp, []byte(`
version: 1
hosts:
  atlas:
    tailnet: 100.64.0.1
    role: worker
    promoted_marker: m-rev
    backups: [{id: vault, report: docker/restic/stage/reports/vault.json, service: vw}]
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m, backup_reports: docker/restic/stage/reports}
failover_groups:
  a: {home: atlas, backups: [heracles]}
services:
  vw: {compose: docker/vaultwarden, home: atlas, fallbacks: [heracles], failover: a}
`), 0o644)
	sp := filepath.Join(dir, "state.db")
	job := func(host string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run([]string{"backup", "job", "--manifest", mp, "--host", host, "--state", sp}, &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, _, errb := job("heracles"); code != 1 {
		t.Errorf("no placement recorded yet: the job is told nothing and runs as written: %d %s", code, errb)
	}
	db, err := state.Open(sp)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	db.SetGroupMarker(context.Background(), state.GroupMarker{Group: "a", Seen: now})
	db.Close()
	for _, host := range []string{"atlas", "heracles"} {
		if code, out, errb := job(host); code != 0 || out != "" {
			t.Errorf("%s, group a at home: %d %q %s", host, code, out, errb)
		}
	}

	// heracles promoted: it backs up Vaultwarden and reports it, Atlas writes no report for it
	db, _ = state.Open(sp)
	db.SetGroupMarker(context.Background(), state.GroupMarker{Group: "a", Present: true, Since: now, Seen: now})
	db.Close()
	if code, out, errb := job("heracles"); code != 0 || out != "add vault "+filepath.Join(dir, "docker/vaultwarden")+"\n" {
		t.Errorf("heracles serving a: %d %q %s", code, out, errb)
	}
	if code, out, errb := job("atlas"); code != 0 || out != "skip vault\n" {
		t.Errorf("atlas, a away: %d %q %s", code, out, errb)
	}
	if code, _, _ := job(""); code != 1 {
		t.Errorf("a host not found from its address is an error: %d", code)
	}
}

func TestBackupUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"backup"}, &out, &errb); code != 2 || !bytes.Contains(errb.Bytes(), []byte("add <id> <dir>")) {
		t.Errorf("%d %s", code, errb.String())
	}
}
