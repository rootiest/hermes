// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const updateManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
`

// A sync pulls nothing while the group is not idle: the kill switch, a drill, a promotion (the standby's images are then the live ones), a plan.
func TestASyncOfTheStandbyWaitsForAnIdleGroup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := loadManifestFromString(updateManifest)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := state.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if p := syncProblems(ctx, m, "a", home, db); len(p) != 0 {
		t.Fatalf("an idle group: %v", p)
	}
	os.MkdirAll(filepath.Join(home, ".config", "hermes"), 0o700)
	os.WriteFile(defaultKillSwitch(), nil, 0o600)
	os.MkdirAll(dataDir(), 0o700)
	failover.WriteDrill(failover.DrillPath(dataDir(), "a"), failover.DrillMode{Home: failover.DrillDown, Until: time.Now().Add(time.Hour)})
	db.SaveShadow(ctx, failover.LiveStateKey("a"), []byte(`{"promoted":true}`), time.Now())
	got := strings.Join(syncProblems(ctx, m, "a", home, db), "; ")
	for _, want := range []string{"kill switch", "drill mode is on", "promoted"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not among the reasons: %s", want, got)
		}
	}
}

func TestUpdateServicesRunsOnTheFirstBackupOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	mf := filepath.Join(dir, "m.yaml")
	os.WriteFile(mf, []byte(updateManifest), 0o600)
	var out, errb bytes.Buffer
	if code := run([]string{"update", "services", "--manifest", mf, "--host", "atlas", "a"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "run this on heracles") {
		t.Errorf("on the home: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"update", "services", "--manifest", mf, "--host", "heracles", "zz"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "no failover group") {
		t.Errorf("an unknown group: %d %q", code, errb.String())
	}
	if code := run([]string{"update"}, &out, &errb); code != 2 {
		t.Errorf("usage: %d", code)
	}
}
