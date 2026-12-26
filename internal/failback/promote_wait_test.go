// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// A promotion waits for the installs into its standby copies after its marker is set and before a copy starts, under the step's own name, so that a plan
// recorded by an earlier release is carried on.
func TestAPromotionWaitsForTheInstallsThatRun(t *testing.T) {
	m := load(t, plansFleet)
	s := m.Services["gitea"]
	s.Replica = &manifest.Replica{Mode: manifest.ModeOn, Install: true}
	m.Services["gitea"] = s
	home := t.TempDir()
	b := Backup{M: m, Group: "a", Self: "heracles", HomeDir: home, Steps: &executor.Steps{Home: home}}
	plain, err := PromotePlan(b)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(home, "docker/standby/PROMOTED")
	var waited []string
	b.WaitInstalls = func(_ context.Context, services []string) {
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("the marker is set first: %v", err)
		}
		waited = services
	}
	p, err := PromotePlan(b)
	if err != nil || names(p) != names(plain) {
		t.Fatalf("the same steps: %v\n%s", err, names(p))
	}
	for _, st := range p.Steps {
		if strings.HasPrefix(st.Name, "set the promoted marker") {
			if err := st.Do(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(waited) != 1 || waited[0] != "gitea" {
		t.Errorf("the services with a replica: %v", waited)
	}
}
