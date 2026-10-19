// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const fleet = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m}
failover_groups:
  a: {home: atlas, backups: [heracles]}
services:
  gitea:
    compose: docker/gitea
    home: atlas
    fallbacks: [heracles]
    failover: a
    data:
      - {path: docker/gitea/data/gitea/gitea.db, kind: sqlite}
      - {path: docker/gitea/data, kind: files, exclude: [gitea/gitea.db*, gitea/queues]}
  portainer:
    compose: docker/portainer
    home: atlas
    fallbacks: [heracles]
    failover: a
    data:
      - {path: docker/portainer/data/portainer.db, kind: boltdb, standby: docker/portainer/standby-data/portainer.db}
      - {path: docker/portainer/data, kind: files, exclude: [portainer.db], standby: docker/portainer/standby-data}
  memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}
`

func load(t *testing.T, y string) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLentServices(t *testing.T) {
	svcs, err := LentServices(load(t, fleet), "a", "/home/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(svcs) != 2 || svcs[0].Name != "gitea" || svcs[1].Name != "portainer" {
		t.Fatalf("the group's services with data (memos has none): %+v", svcs)
	}
	g := svcs[0]
	if len(g.Subjects) != 1 || g.Subjects[0].Name != "d0.db" || g.Subjects[0].Src != "/home/r/docker/gitea/data/gitea/gitea.db" || g.Subjects[0].Plain {
		t.Errorf("gitea's database: %+v", g.Subjects)
	}
	if len(g.Trees) != 1 || g.Trees[0].Name != "d1" || g.Trees[0].Root != "/home/r/docker/gitea/data" || len(g.Trees[0].Excludes) != 2 {
		t.Errorf("gitea's tree, with its excludes: %+v", g.Trees)
	}
	p := svcs[1]
	if len(p.Subjects) != 1 || p.Subjects[0].Name != "d0" || !p.Subjects[0].Plain || p.Subjects[0].Src != "/home/r/docker/portainer/standby-data/portainer.db" {
		t.Errorf("portainer's BoltDB, from its standby location, copied as it is: %+v", p.Subjects)
	}
	if len(p.Trees) != 1 || p.Trees[0].Root != "/home/r/docker/portainer/standby-data" {
		t.Errorf("portainer's files from the standby location: %+v", p.Trees)
	}
	if _, err := LentServices(load(t, strings.Replace(fleet, "{path: docker/gitea/data/gitea/gitea.db, kind: sqlite}", "{path: gitea.db, kind: sqlite, volume: gitea_data}", 1)), "a", "/h"); err == nil || !strings.Contains(err.Error(), "folders only") {
		t.Errorf("a volume: %v", err)
	}
}

func TestStagedServicesNameWhatIsLent(t *testing.T) {
	m := load(t, strings.Replace(fleet, "kind: files, exclude: [gitea/gitea.db*, gitea/queues]}", "kind: files, exclude: [gitea/gitea.db*, gitea/queues], ignore_mode: true}", 1))
	lent, _ := LentServices(m, "a", "/backup")
	staged, err := StagedServices(m, "a", "/home/r")
	if err != nil || len(staged) != len(lent) {
		t.Fatalf("%+v %v", staged, err)
	}
	for i := range lent {
		if staged[i].Name != lent[i].Name || len(staged[i].Subjects) != len(lent[i].Subjects) || len(staged[i].Trees) != len(lent[i].Trees) {
			t.Fatalf("%d: %+v and %+v", i, staged[i], lent[i])
		}
		for j := range lent[i].Subjects {
			if staged[i].Subjects[j].Name != lent[i].Subjects[j].Name || staged[i].Subjects[j].SQLite == lent[i].Subjects[j].Plain {
				t.Errorf("%s: %+v and %+v", lent[i].Name, staged[i].Subjects[j], lent[i].Subjects[j])
			}
		}
		for j := range lent[i].Trees {
			if staged[i].Trees[j].Name != lent[i].Trees[j].Name || strings.Join(staged[i].Trees[j].Excludes, ",") != strings.Join(lent[i].Trees[j].Excludes, ",") {
				t.Errorf("%s: %+v and %+v", lent[i].Name, staged[i].Trees[j], lent[i].Trees[j])
			}
		}
	}
	g, p := staged[0], staged[1]
	if g.Trees[0].Home != "/home/r/docker/gitea/data" || !g.Trees[0].IgnoreMode || !g.Subjects[0].SQLite {
		t.Errorf("gitea: %+v", g)
	}
	if p.Trees[0].Home != "/home/r/docker/portainer/data" || p.Trees[0].IgnoreMode || p.Subjects[0].SQLite {
		t.Errorf("portainer: the home's own path, not the standby's: %+v", p)
	}
	if _, err := StagedServices(load(t, strings.Replace(fleet, "{path: docker/gitea/data/gitea/gitea.db, kind: sqlite}", "{path: gitea.db, kind: sqlite, volume: gitea_data}", 1)), "a", "/h"); err == nil || !strings.Contains(err.Error(), "folders only") {
		t.Errorf("a volume: %v", err)
	}
	if d := StageDir("/home/r", "a"); d != "/home/r/.hermes-failback/a/stage" {
		t.Errorf("stage dir %s", d)
	}
}
