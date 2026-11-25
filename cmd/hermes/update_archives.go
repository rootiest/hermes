// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"

	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const updateArchivesUsage = `usage: hermes update archives [--verify] [--json] [group|services ...]`

// updateArchives is `hermes update archives`: the files updates keep in ~/.hermes-update (the data archive and the compose file from before), by
// update, newest first; with --verify each .tgz is read through to check it. Read-only. It is how an account that cannot read the owner's home
// (the agents user, through the hermes wrapper) sees that an update's way back is there.
func updateArchives(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("update archives", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verify := fs.Bool("verify", false, "read each .tgz through to its end (gzip checksum, every tar entry)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	root := filepath.Join(home, ".hermes-update")
	as, err := update.ListArchives(root, fs.Args(), *verify)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	bad := 0
	for _, a := range as {
		for _, f := range a.Files {
			if f.OK != nil && !*f.OK {
				bad++
			}
		}
	}
	if *asJSON {
		if as == nil {
			as = []update.Archive{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(as); err != nil {
			return 1
		}
	} else {
		printArchives(stdout, root, as)
	}
	if bad > 0 {
		fmt.Fprintf(stderr, "hermes: %d archive(s) failed the check\n", bad)
		return 1
	}
	return 0
}

func printArchives(w io.Writer, root string, as []update.Archive) {
	if len(as) == 0 {
		fmt.Fprintf(w, "no update archives in %s\n", root)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "DIR\tPLAN\tTIME (UTC)\tFILE\tSIZE\tMODE\tCHECK")
	var total int64
	for _, a := range as {
		for i, f := range a.Files {
			dir, plan, when := a.Dir, a.Plan, a.Time.Format("2006-01-02 15:04")
			if i > 0 {
				dir, plan, when = "", "", ""
			}
			check := f.Check
			if check == "" {
				check = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", dir, plan, when, f.Name, update.HumanBytes(f.Size), f.Mode, check)
		}
		total += a.Size()
	}
	tw.Flush()
	fmt.Fprintf(w, "%d update(s), %s in %s\n", len(as), update.HumanBytes(total), root)
}
