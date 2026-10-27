// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/icons"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const iconsUsage = `usage:
  hermes icons check [--manifest FILE] [--json] <rootiest-icons checkout>   every declared icon and target source exists in a checkout
  hermes icons status [--json] [--host H] [--manifest FILE]                 what is deployed on this host against upstream (reads the files now)
  hermes icons refresh [--host H] [--manifest FILE]                         fetch what rootiest-icons says about this host's icons now
  hermes icons mark SERVICE [--target SOURCE] [--commit SHA] [--checkout DIR] [--note TEXT]
                                                                            record that a record: true target was deployed from the file as of a commit
  hermes icons mark --baseline --as-of TIME [--force] [--note TEXT]         record every record target as current as of a moment (RFC 3339, UTC)
  hermes icons deploy SERVICE [--target SOURCE] [--apply] [--force]         replace the service's icons with upstream (a backup each run)
`

func runIcons(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "deploy" {
		return runIconsDeploy(args[1:], stdout, stderr)
	}
	if len(args) > 0 && (args[0] == "status" || args[0] == "refresh" || args[0] == "mark") {
		return runIconsHost(args[0], args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprint(stderr, iconsUsage)
		return 2
	}
	fs := flag.NewFlagSet("icons check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mf := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: hermes icons check [--manifest FILE] [--json] <rootiest-icons checkout>")
		return 2
	}
	if *mf == "" {
		if *mf = defaultManifestPath(); *mf == "" {
			fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v); use --manifest\n", manifestSearch())
			return 1
		}
	}
	m, err := loadManifest(*mf)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if err := m.Validate(); err != nil {
		fmt.Fprintf(stderr, "hermes: %s is not valid: %v\n", *mf, err)
		return 1
	}
	res, err := icons.Check(m, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if *asJSON {
		if code := printJSON(stdout, stderr, res); code != 0 {
			return code
		}
	} else {
		for _, u := range res.Missing {
			fmt.Fprintf(stdout, "MISSING  %s: %s is %q, which is not in icons/color/\n", u.Service, u.Role, u.Name)
		}
		for _, t := range res.MissingSources {
			fmt.Fprintf(stdout, "MISSING  %s: icon target source %q is not in icons/\n", t.Service, t.Source)
		}
		for _, n := range res.Unused {
			fmt.Fprintf(stdout, "unused   %s (no service declares it)\n", n)
		}
		if len(res.Missing) == 0 && len(res.MissingSources) == 0 {
			fmt.Fprintf(stdout, "ok: every declared icon exists (%d uses, %d targets)\n", len(icons.Uses(m)), len(icons.Targets(m)))
		}
	}
	if len(res.Missing) > 0 || len(res.MissingSources) > 0 {
		return 1
	}
	return 0
}

// runIconsHost is status and refresh: both work on this host's own targets and its state database, as the daemon does.
func runIconsHost(sub string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("icons "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	mf := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	host := fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	dockerSocket := fs.String("docker", dockeract.DefaultSocket, "Docker socket")
	asJSON := fs.Bool("json", false, "print JSON (status)")
	var target, commit, checkout, note, asOf *string
	var baseline, force *bool
	if sub == "mark" {
		target = fs.String("target", "", "the target's source file (needed when the service has several record targets)")
		commit = fs.String("commit", "", "the rootiest-icons commit the deployed file came from (default: the file's newest commit upstream)")
		checkout = fs.String("checkout", "", "a local rootiest-icons checkout to read the file at that commit from (default: Gitea)")
		note = fs.String("note", "", "free text kept with the record")
		baseline = fs.Bool("baseline", false, "record every record target of this host as current as of --as-of")
		asOf = fs.String("as-of", "", "with --baseline: the moment the icons were current, RFC 3339 (2026-10-16T23:59:59Z)")
		force = fs.Bool("force", false, "with --baseline: replace records that exist")
	}
	rest, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	switch {
	case sub != "mark" && len(rest) != 0,
		sub == "mark" && *baseline && len(rest) != 0,
		sub == "mark" && !*baseline && len(rest) != 1,
		sub == "mark" && *baseline && *asOf == "",
		sub == "mark" && !*baseline && (*asOf != "" || *force):
		fmt.Fprint(stderr, iconsUsage)
		return 2
	}
	var asOfTime time.Time
	if sub == "mark" && *baseline {
		if asOfTime, err = time.Parse(time.RFC3339, *asOf); err != nil {
			fmt.Fprintf(stderr, "hermes: --as-of must be RFC 3339 like 2026-10-16T23:59:59Z: %v\n", err)
			return 2
		}
	}
	path := *mf
	if path == "" {
		if path = defaultManifestPath(); path == "" {
			fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v); use --manifest\n", manifestSearch())
			return 1
		}
	}
	m, err := loadManifest(path)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if err := m.Validate(); err != nil {
		fmt.Fprintf(stderr, "hermes: %s is not valid: %v\n", path, err)
		return 1
	}
	self := *host
	if self == "" {
		if self = catalog.Self(m); self == "" {
			fmt.Fprintln(stderr, "hermes: this host's tailnet address is not in the manifest; use --host")
			return 1
		}
	}
	if _, ok := m.Hosts[self]; !ok {
		fmt.Fprintf(stderr, "hermes: host %q is not in the manifest\n", self)
		return 1
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	mon := newIconMonitor(m, self, home, *dockerSocket, db, func(f string, a ...any) { fmt.Fprintf(stderr, f+"\n", a...) })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if sub == "mark" {
		mk := &icons.Marker{M: m, Self: self, State: db, Fetch: newIconFetcher()}
		if *baseline {
			code := 0
			for _, r := range mk.Baseline(ctx, asOfTime, *force, *note) {
				switch {
				case r.Err != nil:
					fmt.Fprintf(stdout, "ERROR    %s  %s: %v\n", r.Service, r.Source, r.Err)
					code = 1
				case r.Skipped != "":
					fmt.Fprintf(stdout, "kept     %s  %s: %s (--force replaces it)\n", r.Service, r.Source, r.Skipped)
				default:
					fmt.Fprintf(stdout, "recorded %s  %s  at %.8s\n", r.Service, r.Source, r.Record.SourceCommit)
				}
			}
			return code
		}
		r, err := mk.Mark(ctx, rest[0], *target, *commit, *checkout, *note)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "recorded %s  %s  at %.8s (sha256 %.12s)\n", r.Service, r.Source, r.SourceCommit, r.SHA256)
		return 0
	}
	if sub == "refresh" {
		mon.Tracker.Refresh(ctx)
		errs, _ := mon.Tracker.Errors()
		ups, err := db.Upstreams(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		mine := map[string]bool{}
		for _, s := range icons.SourcesFor(m, self) {
			mine[s] = true
		}
		for _, u := range ups {
			if !mine[u.Source] {
				continue
			}
			switch {
			case errs[u.Source] != nil:
				fmt.Fprintf(stdout, "ERROR    %s: %v (cache kept)\n", u.Source, errs[u.Source])
			case !u.MissingSince.IsZero():
				fmt.Fprintf(stdout, "MISSING  %s\n", u.Source)
			default:
				fmt.Fprintf(stdout, "ok       %s  %.8s  %s\n", u.Source, u.Commit, u.CommitMsg)
			}
		}
		fmt.Fprintf(stdout, "%d files for %s\n", len(mine), self)
		if len(errs) > 0 {
			return 1
		}
		return 0
	}
	// status: judge now, from the cache (run refresh first for a fresh upstream)
	rep, err := mon.Eval.Evaluate(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if *asJSON {
		if code := printJSON(stdout, stderr, rep); code != 0 {
			return code
		}
	} else {
		printIconReport(stdout, rep)
	}
	for _, f := range rep.Findings {
		if f.Severity == "warn" || f.Severity == "error" {
			return 1
		}
	}
	return 0
}

func printIconReport(w io.Writer, rep *icons.Report) {
	if len(rep.Targets) == 0 && len(rep.Findings) == 0 {
		fmt.Fprintf(w, "%s: no icon targets\n", rep.Host)
		return
	}
	for _, t := range rep.Targets {
		where := t.Where
		if where == "" {
			where = "(record)"
		}
		fmt.Fprintf(w, "%-17s %-12s %-9s %s  <-  %s\n", t.State, t.Service, t.Way, where, t.Source)
		if t.Detail != "" && t.State != icons.StateCurrent {
			fmt.Fprintf(w, "%-17s %s\n", "", t.Detail)
		}
	}
	if len(rep.Untracked) > 0 {
		fmt.Fprintf(w, "untracked: %s (a logo, but no icon_targets and no reason)\n", strings.Join(rep.Untracked, ", "))
	}
	cur := 0
	for _, t := range rep.Targets {
		if t.State == icons.StateCurrent {
			cur++
		}
	}
	fmt.Fprintf(w, "%s: %d targets, %d current, %d findings\n", rep.Host, len(rep.Targets), cur, len(rep.Findings))
}
