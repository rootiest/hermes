// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/composecheck"
)

const composeUsage = `usage: hermes compose check [--manifest F] [--host H] [--json] [<project dir>...]
       hermes compose trim [--keep N] [--dry-run] [<project dir>...]
       hermes compose perms [--dry-run] [--json] [<path>...]`

// runCompose is hermes compose check: this host's Compose projects against the compose standard. Exit 0 clean (warnings allowed), 1 errors,
// 2 could not check. hermes compose trim is the daemon's .bak/ trimming, run by hand; hermes compose perms takes files back to the owner.
func runCompose(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "trim" {
		return runComposeTrim(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "perms" {
		return runComposePerms(args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintln(stderr, composeUsage)
		return 2
	}
	fs := flag.NewFlagSet("compose check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	manifestPath := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	host := fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
	asJSON := fs.Bool("json", false, "print JSON")
	daemon := fs.String("daemon-json", "/etc/docker/daemon.json", "Docker's daemon configuration, for H1 (empty skips it)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	path := *manifestPath
	if path == "" {
		path = defaultManifestPath()
	}
	if path == "" {
		fmt.Fprintln(stderr, "hermes: no manifest found; use --manifest")
		return 2
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", path, err)
		return 2
	}
	self := *host
	if self == "" {
		if self = catalog.Self(m); self == "" {
			fmt.Fprintln(stderr, "hermes: this host's tailnet address is not in the manifest; use --host to say which host this is")
			return 2
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 2
	}
	fs2, err := composecheck.Check(composecheck.Options{Home: home, Host: self, Manifest: m, Dirs: fs.Args(), DaemonJSON: *daemon})
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 2
	}
	if *asJSON {
		if fs2 == nil {
			fs2 = []composecheck.Finding{}
		}
		if code := printJSON(stdout, stderr, fs2); code != 0 {
			return code
		}
	} else {
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		for _, f := range fs2 {
			who := f.Project
			if f.Service != "" {
				who += "/" + f.Service
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", f.Rule, f.Level, who, f.Detail)
		}
		tw.Flush()
	}
	for _, f := range fs2 {
		if f.Level == "error" {
			return 1
		}
	}
	return 0
}

// runComposeTrim keeps the newest copies of each file in every project's .bak/ (all of ~/docker, or the folders given) and removes the rest; only
// copies named <file>.<YYYYMMDDHHMMSS> count. Exit 0 done, 1 something could not be removed or read, 2 bad usage.
func runComposeTrim(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("compose trim", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keep := fs.Int("keep", composecheck.BackupKeep, "copies of each file to keep")
	dry := fs.Bool("dry-run", false, "remove nothing; list what would be removed")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 2
	}
	ts, err := composecheck.TrimBackups(home, fs.Args(), *keep, *dry)
	verb := "removed"
	if *dry {
		verb = "would remove"
	}
	for _, t := range ts {
		fmt.Fprintf(stdout, "%s %s/.bak/%s\n", verb, t.Project, t.File)
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		if ts == nil && *keep < 1 {
			return 2
		}
		return 1
	}
	return 0
}
