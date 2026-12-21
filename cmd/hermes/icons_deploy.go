// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/icons"
)

const iconsDeployUsage = `usage: hermes icons deploy SERVICE [--target SOURCE] [--apply] [--force] [--backup-dir DIR] [--manifest FILE] [--host H] [--state FILE]

Replaces the service's icon targets with their file as published at pages.rootiest.fyi/icons (docs/rollout/backups-and-icon-deploys.md, M5f). Without --apply it prints
the plan and changes nothing. With it, each stale target (each target, with --force) is backed up, written and read back; the run's folder
under --backup-dir holds the old files and deploy.json, the deployment record.

  a file on a host, or in a container (through its bind mount): on that host, and only while the service's group is served there
  a Pocket ID logo or application image: from the workstation, with ROOTIEST_ID_API_KEY set (as for rid.sh) and --manifest
  the hub's images: a hub release; verified only

--backup-dir defaults to ~/.local/share/hermes/icon-backups on a host and ~/projects/rootiest-icons/backup on the workstation.
Exit 1 when a target fails (the old files are in the run's folder).
`

func runIconsDeploy(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("icons deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, iconsDeployUsage) }
	mf := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	host := fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address; none on the workstation)")
	statePath := fs.String("state", defaultStatePath(), "state database (where the failover groups are served)")
	dockerSocket := fs.String("docker", dockeract.DefaultSocket, "Docker socket")
	target := fs.String("target", "", "only the target with this source")
	apply := fs.Bool("apply", false, "deploy (default: print the plan)")
	force := fs.Bool("force", false, "with --apply: also write the targets that are current")
	backupDir := fs.String("backup-dir", "", "where each run's folder of old files and deploy.json goes")
	rest, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(rest) != 1 || (*force && !*apply) {
		fmt.Fprint(stderr, iconsDeployUsage)
		return 2
	}
	path := *mf
	if path == "" {
		if path = defaultManifestPath(); path == "" {
			fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v); use --manifest\n", manifestSearch())
			return 1
		}
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	self := *host
	if self == "" {
		self = catalog.Self(m) // "" on the workstation
	} else if _, ok := m.Hosts[self]; !ok {
		fmt.Fprintf(stderr, "hermes: host %q is not in the manifest\n", self)
		return 1
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	key := os.Getenv("ROOTIEST_ID_API_KEY")
	if key == "" {
		key = os.Getenv("ROOTIEST_ID_TOKEN")
	}
	d := &icons.Deployer{M: m, Self: self, Home: home, Read: icons.Reader{Home: home}, Fetch: newIconFetcher(), PocketIDKey: key, BackupDir: *backupDir}
	if self != "" {
		docker := dockeract.New(*dockerSocket)
		d.Read.Docker, d.Binds = docker, docker
		served := map[string]string{}
		if _, _, v, err := recordedPlacement(path, self, *statePath); err == nil {
			for _, g := range v.Groups {
				served[g.Name] = g.Owner
			}
		} else {
			fmt.Fprintf(stderr, "hermes: where the failover groups are served is not known (%v): their services' files are refused\n", err)
		}
		d.ServedBy = func(g string) string { return served[g] }
		if d.BackupDir == "" {
			d.BackupDir = filepath.Join(dataDir(), "icon-backups")
		}
	} else if d.BackupDir == "" {
		d.BackupDir = filepath.Join(home, "projects", "rootiest-icons", "backup")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	run, err := d.Deploy(ctx, rest[0], *target, *apply, *force)
	if run != nil {
		for _, st := range run.Steps {
			what := st.Action
			switch {
			case st.Result != "" && st.Result != "ok":
				what = "FAILED"
			case st.Result == "ok":
				what = "replaced"
			case st.Action == icons.ActionReplace:
				what = "would replace"
			}
			fmt.Fprintf(stdout, "%-13s %-9s %s  <-  %s\n", what, st.Adapter, st.Where, st.Source)
			switch {
			case st.Reason != "":
				fmt.Fprintf(stdout, "%-13s %s\n", "", st.Reason)
			case st.Result != "" && st.Result != "ok":
				fmt.Fprintf(stdout, "%-13s %s\n", "", st.Result)
			case st.Action == icons.ActionReplace:
				fmt.Fprintf(stdout, "%-13s %.12s -> %.12s\n", "", shaOrNone(st.Old), st.New)
			}
		}
		if run.Dir != "" {
			fmt.Fprintf(stdout, "backup and record: %s\n", run.Dir)
		} else if !*apply {
			fmt.Fprintln(stdout, "plan only: nothing changed (--apply deploys)")
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	return 0
}

func shaOrNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
