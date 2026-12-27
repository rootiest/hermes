// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// stringList is a flag that can be given several times.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

const replicateUsage = `usage:
  hermes replicate snapshot [--wait D] SRC.db DST.db        a consistent, checked copy of a SQLite database (read-only on SRC)
  hermes replicate digest   [--wait D] [--json] DB          what a database holds, as hashes: schema and per-table rows
  hermes replicate compare  [--volatile T1,T2] A.db B.db    do two databases match? exit 0 for match or explained, 1 for a mismatch
  hermes replicate manifest [--exclude P]... [--no-hash] [--json] DIR   what a tree holds: files, sizes and hashes (symlinks recorded, never followed)
  hermes replicate trees    [--exclude P]... [--moving D] A B   byte-level comparison of two trees; files changed in the last D (default 0: none) are "moving"
  hermes replicate report   [--days N] [--manifest FILE] [--host H] [--state FILE] [--json]  what the recorded comparisons say about the exit criterion (a clean window per subject, 3 days by default; with the manifest, what this host compares and when each will be ready)
  hermes replicate sync     [--apply] [--large] [--owner URL] SERVICE TREE   compare (and with --apply copy) one tree now, by hand: the first big copy needs --large, and so does a
                                                            source that lost most of its data; for a service Hermes installs, TREE may also be a database
snapshot, digest, compare, manifest, trees and report are local (only snapshot writes DST.db); sync fetches from the owner and with --apply installs into the local tree (docs/rollout/replication.md).
`

func runReplicate(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, replicateUsage)
		return 2
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("replicate "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Duration("wait", 60*time.Second, "how long to wait for a writer (rollback-journal databases)")
	var volatile *string
	var asJSON *bool
	var excludes stringList
	var noHash *bool
	var moving *time.Duration
	var days *int
	var statePath, owner, mf, host *string
	var apply, large *bool
	switch sub {
	case "snapshot", "digest":
		if sub == "digest" {
			asJSON = fs.Bool("json", false, "print JSON")
		}
	case "compare":
		volatile = fs.String("volatile", "", "comma-separated tables whose differences are explained, not a mismatch")
	case "manifest":
		fs.Var(&excludes, "exclude", "a path or pattern to leave out (see docs/manifest.md, data exclude); may be repeated")
		noHash = fs.Bool("no-hash", false, "do not hash the files (sizes and times only: fast on a big tree)")
		asJSON = fs.Bool("json", false, "print JSON")
	case "trees":
		fs.Var(&excludes, "exclude", "a path or pattern to leave out; may be repeated")
		moving = fs.Duration("moving", 0, "a file that differs and was modified within this long is moving, not a mismatch")
	case "sync":
		apply = fs.Bool("apply", false, "copy the tree even though the manifest says dry-run (the kill switch still stops it)")
		large = fs.Bool("large", false, "allow more than the byte bound (the first copy of a big tree), and a source that lost most of the data the standby copy has")
		owner = fs.String("owner", "", "the owner's API URL (default: from the manifest)")
		mf = fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
		host = fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
		statePath = fs.String("state", defaultStatePath(), "state database")
	case "report":
		days = fs.Int("days", int(replicate.DefaultWindow/(24*time.Hour)), "the window the clean stretch must cover")
		statePath = fs.String("state", defaultStatePath(), "state database")
		mf = fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml): with it the report lists what this host compares, however little has been compared, and checks the schedule was kept")
		host = fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
		asJSON = fs.Bool("json", false, "print JSON")
	case "help", "-h", "--help":
		fmt.Fprint(stdout, replicateUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "hermes replicate: unknown subcommand %q\n\n%s", sub, replicateUsage)
		return 2
	}
	rest, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	need := map[string]int{"snapshot": 2, "digest": 1, "compare": 2, "manifest": 1, "trees": 2, "report": 0, "sync": 2}[sub]
	if len(rest) != need {
		fmt.Fprintf(stderr, "hermes replicate %s: wrong number of arguments\n\n%s", sub, replicateUsage)
		return 2
	}
	ctx := context.Background()
	switch sub {
	case "snapshot":
		info, err := replicate.SnapshotSQLite(ctx, rest[0], rest[1], *wait)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s: %d bytes, sha256 %s\n", rest[1], info.Bytes, info.SHA256)
	case "digest":
		d, err := replicate.Digest(ctx, rest[0], *wait)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		if *asJSON {
			return printJSON(stdout, stderr, d)
		}
		names := make([]string, 0, len(d.Tables))
		for n := range d.Tables {
			names = append(names, n)
		}
		sort.Strings(names)
		fmt.Fprintf(stdout, "user_version %d, %d schema objects\n", d.UserVersion, len(d.Schema))
		for _, n := range names {
			fmt.Fprintf(stdout, "  %-32s %9d rows  %s\n", n, d.Tables[n].Rows, d.Tables[n].Hash)
		}
		for n, why := range d.Skipped {
			fmt.Fprintf(stdout, "  %-32s skipped: %s\n", n, why)
		}
	case "manifest":
		m, err := replicate.Walk(ctx, rest[0], excludes, !*noHash, nil)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		if *asJSON {
			return printJSON(stdout, stderr, m)
		}
		var files, dirs, links int
		for _, e := range m.Entries {
			switch e.Type {
			case "file":
				files++
			case "dir":
				dirs++
			default:
				links++
			}
		}
		fmt.Fprintf(stdout, "%d files (%d bytes), %d directories, %d symlinks, %d skipped\n", files, m.Bytes(), dirs, links, len(m.Skipped))
		for _, p := range m.Skipped {
			fmt.Fprintf(stdout, "  skipped: %s (not a file, directory or symlink)\n", p)
		}
	case "trees":
		a, err := replicate.Walk(ctx, rest[0], excludes, true, nil)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		b, err := replicate.Walk(ctx, rest[1], excludes, true, nil)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		var newer int64
		if *moving > 0 {
			newer = time.Now().Add(-*moving).UnixNano()
		}
		res := replicate.CompareTrees(a, b, newer)
		fmt.Fprintf(stdout, "%s (%d files against %d)\n", res.Verdict, len(a.Entries), len(b.Entries))
		for _, d := range res.Diffs {
			fmt.Fprintf(stdout, "  %-40s %-8s %s\n", d.Path, d.Kind, d.Detail)
		}
		if res.Verdict == replicate.Mismatch {
			return 1
		}
	case "sync":
		return runReplicateSync(ctx, *mf, *host, *statePath, *owner, rest[0], rest[1], replicate.TreeOptions{Apply: *apply, Large: *large, Shrink: *large}, stdout, stderr)
	case "report":
		db, err := state.Open(*statePath)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		defer db.Close()
		window := time.Duration(*days) * 24 * time.Hour
		stats, err := db.ReplicaStats(ctx, time.Now().Add(-window-24*time.Hour), time.Now().Add(-replicate.FlapLookback))
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		var interval func(service, subject string) time.Duration
		declared := declaredSubjects(*mf, *host)
		if declared != nil {
			every := map[string]time.Duration{}
			for _, d := range declared {
				every[d.Service+"/"+d.Subject] = d.Every
			}
			interval = func(service, subject string) time.Duration { return every[service+"/"+subject] }
			kept := stats[:0:0]
			for _, st := range stats {
				if _, ok := every[st.Service+"/"+st.Subject]; ok {
					kept = append(kept, st)
				}
			}
			stats = kept
		}
		ev := replicate.Assess(stats, time.Now(), window, interval)
		for _, d := range missing(declared, stats) {
			kind := manifest.KindSQLite
			if strings.HasSuffix(d.Subject, "/") {
				kind = manifest.KindFiles
			}
			ev = append(ev, replicate.Evidence{ReplicaStat: state.ReplicaStat{Service: d.Service, Subject: d.Subject, Kind: kind}, Why: "not compared yet"})
		}
		if *asJSON {
			return printJSON(stdout, stderr, ev)
		}
		if len(ev) == 0 {
			fmt.Fprintln(stdout, "no comparisons recorded yet")
			return 0
		}
		ready := 0
		for _, e := range ev {
			status := "waiting: " + e.Why
			if e.Ready {
				status = "READY"
				ready++
			} else if !e.ReadyAt.IsZero() && e.CleanFor < window {
				status += ", ready " + e.ReadyAt.Local().Format("Mon 2 Jan 15:04")
			}
			installed := ""
			if e.Installed > 0 {
				installed = fmt.Sprintf(", %d installed", e.Installed)
			}
			mism := fmt.Sprintf("%d mismatch", e.Mismatches)
			if e.Transient > 0 {
				mism += fmt.Sprintf(" (%d went away at the next run)", e.Transient)
			}
			fmt.Fprintf(stdout, "%-14s %-28s %-6s %5d runs  %d match, %d explained, %s, %d error%s  %s\n",
				e.Service, e.Subject, e.Kind, e.Runs, e.Matches, e.Explained, mism, e.Errors, installed, status)
		}
		fmt.Fprintf(stdout, "%d of %d subjects ready (a clean %d days)\n", ready, len(ev), *days)
	case "compare":
		a, err := replicate.Digest(ctx, rest[0], *wait)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		b, err := replicate.Digest(ctx, rest[1], *wait)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		var vol []string
		for _, t := range strings.Split(*volatile, ",") {
			if t = strings.TrimSpace(t); t != "" {
				vol = append(vol, t)
			}
		}
		res := replicate.Compare(a, b, vol)
		fmt.Fprintln(stdout, res.Verdict)
		for _, d := range res.Diffs {
			fmt.Fprintf(stdout, "  %-32s %-8s %s\n", d.Table, d.Kind, d.Detail)
		}
		if res.Verdict == replicate.Mismatch {
			return 1
		}
	}
	return 0
}

// runReplicateSync compares one tree with the old pull's copy now and, with --apply, copies it. It is how the first big copy (Gitea's 4 GB) is made.
func runReplicateSync(ctx context.Context, manifestPath, host, statePath, owner, service, tree string, opt replicate.TreeOptions, stdout, stderr io.Writer) int {
	if manifestPath == "" {
		if manifestPath = defaultManifestPath(); manifestPath == "" {
			fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v); use --manifest\n", manifestSearch())
			return 1
		}
	}
	m, err := loadManifest(manifestPath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if err := m.Validate(); err != nil {
		fmt.Fprintf(stderr, "hermes: %s is not valid: %v\n", manifestPath, err)
		return 1
	}
	self := host
	if self == "" {
		if self = catalog.Self(m); self == "" {
			fmt.Fprintln(stderr, "hermes: this host's tailnet address is not in the manifest; use --host")
			return 1
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	f := replicaFallbackFor(m, self, home)
	if f == nil {
		fmt.Fprintf(stderr, "hermes: %s keeps no replica of anything in the manifest\n", self)
		return 1
	}
	if owner != "" {
		for i := range f.Services {
			f.Services[i].OwnerURL = strings.TrimRight(owner, "/")
		}
	}
	db, err := state.Open(statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	f.State = db
	f.Sign = replicaSigner(m, self)
	f.Logf = func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }
	run, err := f.SyncTree(ctx, service, tree, opt)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s/%s: %s (%d files, %d bytes copied)\n  %s\n", service, tree, run.Verdict, run.Files, run.Bytes, run.Summary)
	for _, d := range run.Diffs {
		fmt.Fprintf(stdout, "    %-8s %s  %s\n", d.Kind, d.What, d.Detail)
	}
	if run.Verdict == state.VerdictMismatch || run.Verdict == state.VerdictError {
		return 1
	}
	return 0
}

// declaredSubjects reads what this host compares from the manifest, or nil when there is no manifest, it does not load, or this host compares nothing: the
// report then lists whatever has been recorded. The default manifest and the host found from the tailnet address are used when not given.
func declaredSubjects(manifestPath, host string) []replicate.ShadowSubject {
	if manifestPath == "" {
		if manifestPath = defaultManifestPath(); manifestPath == "" {
			return nil
		}
	}
	m, err := loadManifest(manifestPath)
	if err != nil || m.Validate() != nil {
		return nil
	}
	if host == "" {
		if host = catalog.Self(m); host == "" {
			return nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	f := replicaFallbackFor(m, host, home)
	if f == nil {
		return nil
	}
	return shadowSubjects(f, nicknameOf(m, host))
}

// missing lists the declared subjects that have no comparison recorded at all.
func missing(declared []replicate.ShadowSubject, stats []state.ReplicaStat) []replicate.ShadowSubject {
	have := map[string]bool{}
	for _, st := range stats {
		have[st.Service+"/"+st.Subject] = true
	}
	var out []replicate.ShadowSubject
	for _, d := range declared {
		if !have[d.Service+"/"+d.Subject] {
			out = append(out, d)
		}
	}
	return out
}
