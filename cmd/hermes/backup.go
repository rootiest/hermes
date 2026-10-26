// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/backupjob"
)

const backupUsage = `Usage: hermes backup job [--manifest file] [--host name] [--state file]

What this host's restic job adds to its run and writes no report for, because of where the failover groups are served (docs/m5.md, M5d), as
the job's run.sh reads it at its start. One line each:

  add <id> <dir>...   back up these directories (this host serves the group) and report them as <id>
  skip <id>           write no report for <id> (its group is served elsewhere; its stopped copy here is still backed up)

Nothing is printed while every group is served by its home, or when a group's owner is not known. Read-only. Exit 1 when the placement cannot
be read: the job then runs as it is written.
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
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	m, self, v, err := recordedPlacement(*manifestPath, *host, *statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	owners := map[string]string{}
	for _, g := range v.Groups {
		owners[g.Name] = g.Owner
	}
	home, _ := os.UserHomeDir()
	for _, l := range backupjob.Lines(m, self, home, owners) {
		if l.Add {
			fmt.Fprintf(stdout, "add %s %s\n", l.ID, strings.Join(l.Dirs, " "))
		} else {
			fmt.Fprintf(stdout, "skip %s\n", l.ID)
		}
	}
	return 0
}
