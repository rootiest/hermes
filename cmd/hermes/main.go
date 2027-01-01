// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Command hermes is the per-host agent for the Rootiest servers.
package main

import (
	"fmt"
	"io"
	"os"
)

// version is stamped at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "version", "--version":
		fmt.Fprintln(stdout, "hermes", version)
		return 0
	case "run":
		return runDaemonCmd(args[1:], stdout, stderr)
	case "catalog":
		return runCatalog(args[1:], stdout, stderr)
	case "drift":
		return runDrift(args[1:], stdout, stderr)
	case "probe":
		return runProbe(args[1:], stdout, stderr)
	case "icons":
		return runIcons(args[1:], stdout, stderr)
	case "manifest":
		return runManifest(args[1:], stdout, stderr)
	case "tasks", "task":
		return runTasks(args[1:], stdout, stderr)
	case "issues":
		return runIssues(args[1:], stdout, stderr)
	case "replicate":
		return runReplicate(args[1:], stdout, stderr)
	case "job":
		return runJob(args[1:], stdout, stderr)
	case "notify":
		return runNotify(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "devices":
		return runDevices(args[1:], stdout, stderr)
	case "maintenance":
		return runMaintenance(args[1:], stdout, stderr)
	case "failover":
		return runFailover(args[1:], stdout, stderr)
	case "placement":
		return runPlacement(args[1:], stdout, stderr)
	case "backup":
		return runBackup(args[1:], stdout, stderr)
	case "keys":
		return runKeys(args[1:], stdout, stderr)
	case "release":
		return runRelease(args[1:], stdout, stderr)
	case "update":
		return runUpdate(args[1:], stdout, stderr)
	case "dns":
		return runDNS(args[1:], stdout, stderr)
	case "docs":
		return runDocs(args[1:], stdout, stderr)
	case "compose":
		return runCompose(args[1:], stdout, stderr)
	case "completion", "completions":
		return runCompletion(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	}
	fmt.Fprintf(stderr, "hermes: unknown command %q\n\n", args[0])
	usage(stderr)
	return 2
}

func usage(w io.Writer) {
	fmt.Fprint(w, `hermes: per-host agent for the Rootiest servers

Usage: hermes <command>

Commands:
  version                    print the version
  manifest check|hosts|sign|verify <file>   validate, list hosts in deploy order, sign, or verify a manifest
  run [flags]                serve this host's catalog and the fleet view on the tailnet (the daemon)
  probe show|net             the heartbeat pages Hermes would serve (docs/heartbeat.md), or the connectivity probe
  icons check <checkout>     check that every icon the manifest declares exists in a rootiest-icons checkout
  icons status|refresh|mark|deploy   deployed icons against upstream, fetch upstream, mark record targets, or deploy
  replicate snapshot|digest|compare|manifest|trees|report|sync   SQLite/tree snapshots, comparisons, readiness report, and sync (docs/rollout/replication.md)
  tasks list | plan | run | history | show   the maintenance tasks on this host (docs/tasks.md)
  issues [fixed|ignore|broken ID...]   the issues the weekly digest shows, and their tags (docs/digest.md)
  job run <name> -- <command>   run a cron job and record that it ran (docs/tasks.md); job list shows what has been seen
  failover status|events|check|takeover|move|hold|release|drill|...   the failover groups: what is decided and why, moving or holding one; 'failover -h' lists all (docs/rollout/failover.md)
  placement [--json]         who serves each failover group, as this host last heard it (docs/rollout/failover.md)
  backup job                 what this host's restic job adds and leaves unreported, from the placement (docs/rollout/backups-and-icon-deploys.md, M5d)
  keys init|show             this host's identity key: make it, or print its public half for the manifest (docs/security.md)
  release keygen|keys|sign|deploy   a deploy's signatures: the release key, the pinned keys, signing, and approval with a passkey (docs/passkey-deploys.md)
  dns plan|live|apply        plan DNS records, inspect live targets, or apply DNS changes (docs/flip.md)
  update services <group>    whether the standby holds its home's images; --sync-standby pulls them; --home [--apply] updates the home (docs/rollout/failover.md)
  update [--dry-run] all|<service>   update every service on this host within its tag, one at a time, rolled back on failure (docs/rollout/failover.md)
  update archives [--verify]   what updates keep in ~/.hermes-update to roll back with; --verify reads each archive through (docs/rollout/failover.md)
  update resolve [--yes] <service>|<group>   what a failed update holds; --yes releases it once a person has put it right (docs/rollout/failover.md)
  notify [check|log]         send a notification, check the notifiers, or read the log of what was sent (docs/notify.md)
  devices                   the smart home devices watched here, and when they went offline, came back or got too cold or too warm (docs/devices.md)
                            devices open|close|windows: say that something about a device is known, so it is not reported
  maintenance on|off|status  hold this host's notifications below critical during planned work; ends by itself (docs/maintenance.md)
  status post|list|delete|sync   write on the status page's Recent events list, for an audience you name (docs/status-messages.md)
  docs --manifest F --out D  write the estate's reference files from the fleet view; --check says if they are current (docs/rollout/generated-docs.md)
  catalog [flags]            what runs on this host now (services, containers, memory, exposed ports)
  drift [flags]              differences between the manifest and what runs (exit 1 if any is an error)
  compose check [dir...]     this host's Compose projects against the compose standard (exit 1 if any is an error)
  compose perms [path...]    hand what the agents user owns in ~/docker back to the owner; env files made private (docs/compose.md)
  completion fish            print fish completions: hermes completion fish > ~/.config/fish/completions/hermes.fish
  help                       print this help

Every command is documented under docs/ (docs/README.md lists them).
`)
}
