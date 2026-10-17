// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

const replicateUsage = `usage:
  hermes replicate snapshot [--wait D] SRC.db DST.db        a consistent, checked copy of a SQLite database (read-only on SRC)
  hermes replicate digest   [--wait D] [--json] DB          what a database holds, as hashes: schema and per-table rows
  hermes replicate compare  [--volatile T1,T2] A.db B.db    do two databases match? exit 0 for match or explained, 1 for a mismatch
Local only: nothing is transferred and nothing but DST is written (docs/m3.md).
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
	switch sub {
	case "snapshot", "digest":
		if sub == "digest" {
			asJSON = fs.Bool("json", false, "print JSON")
		}
	case "compare":
		volatile = fs.String("volatile", "", "comma-separated tables whose differences are explained, not a mismatch")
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
	need := map[string]int{"snapshot": 2, "digest": 1, "compare": 2}[sub]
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
