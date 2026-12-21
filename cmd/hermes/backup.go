// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/backupjob"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const backupUsage = `Usage: hermes backup job [--files dir] [--manifest file] [--host name] [--state file]

What this host's restic job adds to its run and writes no report for, because of where the failover groups are served (docs/rollout/backups-and-icon-deploys.md, M5d), as
the job's run.sh reads it at its start. One line each:

  add <id> <dir>...   back up these directories (this host serves the group) and report them as <id>
  skip <id>           write no report for <id> (its group is served elsewhere; its stopped copy here is still backed up)

Nothing is printed while every group is served by its home, or when a group's owner is not known.

--files dir also writes the job's lists from the manifest's backup_job and backups (docs/rollout/backups-and-icon-deploys.md, M5e) into dir, one entry per line: paths,
mounts (path, or path:ro), excludes, and services (<id> <path>... /stage/dumps/<dump>...). Each file is replaced whole, or not at all.

Exit 1 when the manifest, the host or the placement cannot be read, or the files cannot be written: the job then runs on what it had.
`

func runBackup(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "job" {
		fmt.Fprint(stderr, backupUsage)
		return 2
	}
	fs := flag.NewFlagSet("backup job", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, backupUsage) }
	manifestPath := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	host := fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	filesDir := fs.String("files", "", "write the job's lists (paths, mounts, excludes, services) into this directory")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	m, self, v, err := recordedPlacement(*manifestPath, *host, *statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	home, _ := os.UserHomeDir()
	if *filesDir != "" {
		if err := writeJobFiles(m, self, home, *filesDir); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
	}
	owners := map[string]string{}
	for _, g := range v.Groups {
		owners[g.Name] = g.Owner
	}
	for _, l := range backupjob.Lines(m, self, home, owners) {
		if l.Add {
			fmt.Fprintf(stdout, "add %s %s\n", l.ID, strings.Join(l.Dirs, " "))
		} else {
			fmt.Fprintf(stdout, "skip %s\n", l.ID)
		}
	}
	return 0
}

// writeJobFiles writes self's job lists into dir, each file through a temporary one renamed over it, so the job never reads half a file.
func writeJobFiles(m *manifest.Manifest, self, home, dir string) error {
	f, err := backupjob.JobFiles(m, self, home)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	head := "# written by hermes backup job --files from the manifest (docs/rollout/backups-and-icon-deploys.md, M5e); edit the manifest, not this file\n"
	for _, file := range []struct {
		name  string
		lines []string
	}{{"paths", f.Paths}, {"mounts", f.Mounts}, {"excludes", f.Excludes}, {"services", f.Services}} {
		body := head
		for _, l := range file.lines {
			body += l + "\n"
		}
		p := filepath.Join(dir, file.name)
		if err := os.WriteFile(p+".tmp", []byte(body), 0o644); err != nil {
			return err
		}
		if err := os.Rename(p+".tmp", p); err != nil {
			return err
		}
	}
	return nil
}
