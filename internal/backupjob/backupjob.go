// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package backupjob says what a host's restic job adds to a run, and leaves out of its reports, because of where the failover groups are
// served (docs/rollout/backups-and-icon-deploys.md, M5d), and, from the manifest, what the job backs up at all (Files, M5e). The job (deploy/restic) asks with
// `hermes backup job` at the start of each run.
//
// A backup moves with its service's group unless it stays: while the group is served away from the host that lists the backup, the serving host
// backs the data up and writes the report, and the listing host writes none (it goes on backing up its stopped copies, but a fresh report of a
// stale copy would say the data is safe when the writes are elsewhere).
package backupjob

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Line is one instruction to the job: Add backs up the directories Dirs and reports them as ID; Skip writes no report for ID.
type Line struct {
	Add  bool
	ID   string
	Dirs []string // absolute; only for Add
}

// Moving is the backup's failover group, if the backup moves with it: a backup of a service in a real (not drill) group that does not stay.
func Moving(m *manifest.Manifest, b manifest.Backup) (string, bool) {
	if b.Stays || b.Service == "" {
		return "", false
	}
	g := m.Services[b.Service].Failover
	if fg, ok := m.FailoverGroups[g]; !ok || fg.Drill {
		return "", false
	}
	return g, true
}

// Lines is what self's job adds and skips this run, given who serves each group (owners: group to host; a group missing or "" is unknown,
// and nothing is said about it, so the job runs as it is written). home is self's home directory.
func Lines(m *manifest.Manifest, self, home string, owners map[string]string) []Line {
	var out []Line
	for _, listing := range slices.Sorted(maps.Keys(m.Hosts)) {
		for _, b := range m.Hosts[listing].Backups {
			g, ok := Moving(m, b)
			owner := owners[g]
			if !ok || owner == "" || owner == listing {
				continue
			}
			switch self {
			case owner:
				out = append(out, Line{Add: true, ID: b.ID, Dirs: dirs(m, b, self, home)})
			case listing:
				out = append(out, Line{ID: b.ID})
			}
		}
	}
	return out
}

// Report is a backup report a host publishes besides its own: ID read from Path.
type Report struct {
	ID, Path string
}

// Published are the moving backups self publishes as a backup of their groups: each from self's report folder, where its job writes the
// report while it serves the group. A host without backup_reports publishes none.
func Published(m *manifest.Manifest, self, home string) []Report {
	folder := m.Hosts[self].BackupReports
	if folder == "" {
		return nil
	}
	if !filepath.IsAbs(folder) {
		folder = filepath.Join(home, folder)
	}
	var out []Report
	for _, listing := range slices.Sorted(maps.Keys(m.Hosts)) {
		if listing == self {
			continue
		}
		for _, b := range m.Hosts[listing].Backups {
			if g, ok := Moving(m, b); ok && slices.Contains(m.FailoverGroups[g].Backups, self) {
				out = append(out, Report{ID: b.ID, Path: filepath.Join(folder, b.ID+".json")})
			}
		}
	}
	return out
}

// dirs are where b's data is on host: its paths, or its service's compose directory there.
func dirs(m *manifest.Manifest, b manifest.Backup, host, home string) []string {
	rel := b.Paths
	if len(rel) == 0 {
		rel = []string{m.Services[b.Service].ComposeDir(host)}
	}
	out := make([]string, 0, len(rel))
	for _, p := range rel {
		if !filepath.IsAbs(p) {
			p = filepath.Join(home, p)
		}
		out = append(out, p)
	}
	return out
}

// StageDumps is where the job's container sees dumps.sh's dumps; a backup's dumps are files there.
const StageDumps = "/stage/dumps"

// Files are the job's lists for one run, one entry per line of the file of that name in the job's stage/job (docs/rollout/backups-and-icon-deploys.md, M5e): what it
// backs up and mounts, what it leaves out, and per backup the report's id with the paths (and dumps) it covers. Paths are absolute.
type Files struct {
	Paths, Mounts, Excludes, Services []string
}

// JobFiles are self's job lists from the manifest, with home as the home directory. The placement is not applied: run.sh still adds and
// skips from Lines (M5d). An error when the manifest describes no job for self.
func JobFiles(m *manifest.Manifest, self, home string) (Files, error) {
	h, ok := m.Hosts[self]
	if !ok || h.BackupJob == nil {
		return Files{}, fmt.Errorf("the manifest has no backup_job for %s", self)
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(home, p)
	}
	var f Files
	for _, p := range h.BackupJob.Paths {
		f.Paths = append(f.Paths, abs(p.Path))
		mount := abs(p.Path)
		if p.RO {
			mount += ":ro"
		}
		f.Mounts = append(f.Mounts, mount)
	}
	f.Excludes = slices.Clone(h.BackupJob.Excludes)
	for _, b := range h.Backups {
		line := []string{b.ID}
		for _, p := range b.Paths {
			line = append(line, abs(p))
		}
		for _, d := range b.Dumps {
			line = append(line, StageDumps+"/"+d)
		}
		f.Services = append(f.Services, strings.Join(line, " "))
	}
	return f, nil
}
