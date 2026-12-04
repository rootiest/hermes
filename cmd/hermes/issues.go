// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
)

const issuesUsage = `usage: hermes issues                          the issues of the last 7 days, with their IDs and tags
       hermes issues fixed ID...               it is fixed (it shows as broken again if it happens again)
       hermes issues ignore [--days N] ID...   put it off for N days (default 30); not for a critical issue
       hermes issues broken ID...              take back either

On the host that sends the weekly digest. Docs: docs/digest.md, "Tags".
`

func runIssues(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("issues", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, issuesUsage+"\nflags:\n"); fs.PrintDefaults() }
	mp := fs.String("manifest", "", "manifest file")
	host := fs.String("host", "", "this host's name in the manifest")
	statePath := fs.String("state", defaultStatePath(), "state database")
	days := fs.Int("days", 30, "how long an ignored issue is put off")
	rest, err := parseInterspersed(fs, args)
	if err == flag.ErrHelp {
		return 0
	}
	if err != nil {
		return 2
	}
	st, known := "", true
	if len(rest) > 0 {
		st, known = map[string]string{"fixed": digest.Fixed, "ignore": digest.Ignored, "broken": digest.Broken}[rest[0]]
		rest = rest[1:]
	}
	if !known || (st != "" && len(rest) == 0) || *days < 1 {
		fmt.Fprint(stderr, issuesUsage)
		return 2
	}
	m, self, err := manifestAndSelf(*mp, *host)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if mt := m.Hosts[self].Maintenance; mt == nil || mt.Digest == nil {
		fmt.Fprintf(stderr, "hermes: %s does not send the weekly digest: run this on the host that does\n", self)
		return 1
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	return issuesCmd(newFleetDigest(m, self, nil, db, nil), st, rest, time.Duration(*days)*24*time.Hour, stdout, stderr)
}

// issuesCmd lists the digest's issues, or tags the ones named by ids.
func issuesCmd(d *tasks.FleetDigest, st string, ids []string, ignoreFor time.Duration, stdout, stderr io.Writer) int {
	ctx := context.Background()
	lines, err := d.Issues(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if st == "" {
		if len(lines) == 0 {
			fmt.Fprintln(stdout, "no issues in the last 7 days")
			return 0
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tSTATE\tHOST\tISSUE")
		for _, l := range lines {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", l.ID, l.State, l.Host, strings.TrimPrefix(l.Text, "["+l.State+"] "))
		}
		tw.Flush()
		return 0
	}
	code := 0
	for _, id := range ids {
		var found *digest.Line
		for i := range lines {
			// several lines can be one issue (an update that failed every night): the one still open decides
			if lines[i].ID == id && (found == nil || lines[i].State == digest.Broken || lines[i].Severity == "critical") {
				found = &lines[i]
			}
		}
		err := fmt.Errorf("no such issue in the last 7 days (see `hermes issues`)")
		if found != nil {
			var until time.Time
			if st == digest.Ignored {
				until = time.Now().Add(ignoreFor)
			}
			err = d.Tag(ctx, *found, st, until)
		}
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %s: %v\n", id, err)
			code = 1
			continue
		}
		fmt.Fprintf(stdout, "%s: %s: %s\n", id, st, found.Host+": "+strings.TrimPrefix(found.Text, "["+found.State+"] "))
	}
	return code
}
