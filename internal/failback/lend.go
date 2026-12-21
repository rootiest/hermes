// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package failback moves a failover group's data from its backup home again (docs/rollout/failover.md, M4d, E3): the backup lends its standby copies through
// the M3 machinery, the home fetches them into a staging folder with every hash checked, and installs them after it has set its own aside.
package failback

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// DataName is how one data entry of a service is named between the backup and the home: by its place in the manifest's list, which both read
// from the same signed manifest. A SQLite database is "d<i>.db", any other database and a tree "d<i>".
func DataName(i int, d manifest.Data) string {
	if d.Kind == "sqlite" {
		return fmt.Sprintf("d%d.db", i)
	}
	return fmt.Sprintf("d%d", i)
}

// BackupPath is where the backup keeps a data entry (relative to its home directory): the old pull's copy, the manifest's standby, or else the
// same path as the home.
func BackupPath(d manifest.Data) string {
	if d.Standby != "" {
		return d.Standby
	}
	return d.Path
}

// LentServices are a group's services as the backup lends them: each SQLite database snapshotted, any other database (Portainer's BoltDB) copied
// as it is (the services are stopped), each files entry served as a tree with its excludes. Data in a Docker named volume cannot be lent.
func LentServices(m *manifest.Manifest, group, home string) ([]replicate.OwnerService, error) {
	var out []replicate.OwnerService
	for _, id := range m.GroupServices(group) {
		s := replicate.OwnerService{Name: id}
		for i, d := range m.Services[id].Data {
			if d.Volume != "" {
				return nil, fmt.Errorf("services.%s.data[%d] is in the volume %s: a failback moves folders only", id, i, d.Volume)
			}
			p := BackupPath(d)
			if p == "" {
				return nil, fmt.Errorf("services.%s.data[%d] has no path", id, i)
			}
			abs := p
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(home, p)
			}
			switch d.Kind {
			case "sqlite":
				s.Subjects = append(s.Subjects, replicate.Subject{Name: DataName(i, d), Src: abs})
			case "files":
				s.Trees = append(s.Trees, replicate.TreeSubject{Name: DataName(i, d), Root: abs, Excludes: d.Exclude})
			default:
				s.Subjects = append(s.Subjects, replicate.Subject{Name: DataName(i, d), Src: abs, Plain: true})
			}
		}
		if len(s.Subjects)+len(s.Trees) > 0 {
			out = append(out, s)
		}
	}
	return out, nil
}

// Lend opens the lending window for the home (the backup's plan, after its copies are stopped); undone by closing it.
func Lend(l *replicate.Lender, m *manifest.Manifest, group, homeHost, homeDir string, ttl time.Duration) executor.Step {
	return executor.Step{Name: fmt.Sprintf("lend group %s's standby copies to %s", group, homeHost),
		Do: func(ctx context.Context) error {
			svcs, err := LentServices(m, group, homeDir)
			if err != nil {
				return err
			}
			return l.Lend(ctx, homeHost, svcs, ttl)
		},
		Undo: func(context.Context) error { l.Close(); return nil },
		Redo: true} // the window lives in this process: a plan resumed after a restart opens it again
}

// EndLend closes the window (once the home serves the data).
func EndLend(l *replicate.Lender) executor.Step {
	return executor.Step{Name: "close the lending window", Do: func(context.Context) error { l.Close(); return nil }}
}

// StageDir is the home's staging folder for a group: under its home directory, on the filesystem of the data it replaces, so that the staged
// trees start as hard links and are installed by renames.
func StageDir(homeDir, group string) string {
	return filepath.Join(homeDir, ".hermes-failback", group, "stage")
}

// StagedServices are a group's services as the home receives them: what LentServices lends, named alike, each tree seeded from the home's own.
func StagedServices(m *manifest.Manifest, group, homeDir string) ([]replicate.StagedService, error) {
	var out []replicate.StagedService
	for _, id := range m.GroupServices(group) {
		s := replicate.StagedService{Name: id}
		for i, d := range m.Services[id].Data {
			if d.Volume != "" {
				return nil, fmt.Errorf("services.%s.data[%d] is in the volume %s: a failback moves folders only", id, i, d.Volume)
			}
			if d.Path == "" {
				return nil, fmt.Errorf("services.%s.data[%d] has no path", id, i)
			}
			switch d.Kind {
			case "files":
				home := d.Path
				if !filepath.IsAbs(home) {
					home = filepath.Join(homeDir, home)
				}
				s.Trees = append(s.Trees, replicate.StagedTree{Name: DataName(i, d), Home: home, Excludes: d.Exclude, IgnoreMode: d.IgnoreMode})
			default:
				s.Subjects = append(s.Subjects, replicate.StagedSubject{Name: DataName(i, d), SQLite: d.Kind == "sqlite"})
			}
		}
		if len(s.Subjects)+len(s.Trees) > 0 {
			out = append(out, s)
		}
	}
	return out, nil
}

// Stage fetches the backup's lent copies of a group into the staging folder (the home's receive plan, with its copies stopped and its data
// backed up); undone by removing the staging folder, which holds Hermes's own files and links only.
func Stage(st *replicate.Stager, m *manifest.Manifest, group, homeDir string) executor.Step {
	return executor.Step{Name: fmt.Sprintf("stage group %s's data from its backup", group),
		Do: func(ctx context.Context) error {
			svcs, err := StagedServices(m, group, homeDir)
			if err != nil {
				return err
			}
			for _, s := range svcs {
				if _, err := st.Stage(ctx, s); err != nil {
					return err
				}
			}
			return nil
		},
		Undo: func(context.Context) error { return os.RemoveAll(st.Dir) }}
}
