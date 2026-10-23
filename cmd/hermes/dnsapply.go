// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/edgedns"
)

// applyEntry is one step of an apply's journal: the step, and once it is done, the id of what it made. The journal is written before each step
// and after it, so that `--restore` undoes exactly what was done, even when an apply stopped part way.
type applyEntry struct {
	Step    edgedns.Step `json:"step"`
	Done    bool         `json:"done"`
	Created string       `json:"created,omitempty"`
}

// dnsJournalDir is where the journals are kept (a variable for the tests).
var dnsJournalDir = func() string { return filepath.Join(dataDir(), "dns-apply") }

// dnsApply is `hermes dns apply` (docs/flip.md, step 3): the plan carried out. It creates the targets and the names that have no record and
// repoints the names whose one record says something else; it skips what a load balancer answers for, and refuses to change where a name is
// answered from unless --allow-moves. Without --yes it only shows the steps.
func dnsApply(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dns apply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	statePath := fs.String("state", defaultStatePath(), "state database (for the groups' owners; their homes when it is not there)")
	yes := fs.Bool("yes", false, "make the changes (without it: a dry run)")
	only := fs.String("only", "", "only these names and targets (comma-separated)")
	allowMoves := fs.Bool("allow-moves", false, "allow steps that change the address a name is answered with")
	restore := fs.String("restore", "", "undo the apply of this journal")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, dnsUsage)
		return 2
	}
	if *restore != "" {
		return dnsRestore(*mp, *restore, *yes, stdout, stderr)
	}
	m, zones, wants, tok, code := dnsLoad(*mp, *statePath, stderr)
	if code != 0 {
		return code
	}
	steps := edgedns.Steps(zones, edgedns.Plan(zones, wants), wants, m.DNS.TargetTTL())
	if *only != "" {
		keep := map[string]bool{}
		for _, n := range strings.Split(*only, ",") {
			keep[strings.TrimSpace(n)] = true
		}
		var some []edgedns.Step
		for _, st := range steps {
			if keep[st.Name] {
				some = append(some, st)
				delete(keep, st.Name)
			}
		}
		for n := range keep {
			fmt.Fprintf(stderr, "hermes: %s needs no change (or is no name of the manifest's dns section)\n", n)
		}
		steps = some
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tDO\tTO\tANSWERED FROM\t")
	moves, todo := 0, 0
	for _, st := range steps {
		what := st.Do
		if st.Do == "skip" {
			what += ": " + st.Why
		} else {
			todo++
		}
		answered := orNowhere(st.From) + " (same)"
		if st.Moves() {
			moves++
			answered = orNowhere(st.From) + " -> " + orNowhere(st.To) + "  MOVES"
		} else if st.From == "" && st.Do != "skip" {
			answered = "nothing -> " + orNowhere(st.To)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s %s\t%s\t\n", st.Name, what, st.After.Type, st.After.Content, answered)
	}
	tw.Flush()
	fmt.Fprintf(stdout, "\n%d to change, %d skipped; %d would change the address a name is answered with.\n", todo, len(steps)-todo, moves)
	if moves > 0 && !*allowMoves {
		fmt.Fprintln(stdout, "A step MOVES a name to another address: run again with --allow-moves if that is meant (nothing was changed).")
		if *yes {
			return 1
		}
	}
	if !*yes {
		fmt.Fprintln(stdout, "Dry run: nothing was changed. Run again with --yes to make these changes (a journal is kept for --restore).")
		return 0
	}
	if todo == 0 {
		return 0
	}
	var journal []applyEntry
	for _, st := range steps {
		if st.Do != "skip" {
			journal = append(journal, applyEntry{Step: st})
		}
	}
	jp := filepath.Join(dnsJournalDir(), "apply-"+time.Now().UTC().Format("20060102T150405Z")+".json")
	save := func() error {
		if err := os.MkdirAll(filepath.Dir(jp), 0o700); err != nil {
			return err
		}
		b, _ := json.MarshalIndent(journal, "", "  ")
		tmp := jp + ".tmp"
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, jp)
	}
	if err := save(); err != nil {
		fmt.Fprintf(stderr, "hermes: the journal: %v (nothing was changed)\n", err)
		return 1
	}
	c := &edgedns.Client{Token: tok, Base: dnsAPIBase}
	ctx := context.Background()
	for i := range journal {
		st := journal[i].Step
		var err error
		switch st.Do {
		case "create":
			journal[i].Created, err = c.CreateRecord(ctx, st.Zone, st.After)
		case "repoint":
			err = c.UpdateRecord(ctx, st.Zone, st.After)
		}
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %s: %v\nStopped: %d of %d done. Undo them with: hermes dns apply --restore %s --yes\n", st.Name, err, i, len(journal), jp)
			_ = save()
			return 1
		}
		journal[i].Done = true
		if err := save(); err != nil {
			fmt.Fprintf(stderr, "hermes: the journal: %v (stopped after %s)\n", err, st.Name)
			return 1
		}
		fmt.Fprintf(stdout, "done: %s %s -> %s %s\n", st.Do, st.Name, st.After.Type, st.After.Content)
	}
	fmt.Fprintf(stdout, "%d changes made. Undo them with: hermes dns apply --restore %s --yes\n", len(journal), jp)
	return 0
}

func orNowhere(addr string) string {
	if addr == "" {
		return "nothing"
	}
	return addr
}

// dnsRestore undoes the done steps of a journal, last first: a made record is deleted, a repointed one gets its content, TTL and proxying back.
func dnsRestore(manifestPath, jp string, yes bool, stdout, stderr io.Writer) int {
	b, err := os.ReadFile(jp)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	var journal []applyEntry
	if err := json.Unmarshal(b, &journal); err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", jp, err)
		return 1
	}
	if manifestPath == "" {
		manifestPath = defaultManifestPath()
	}
	m, err := loadManifest(manifestPath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	home, _ := os.UserHomeDir()
	tok, err := dnsToken(m, home)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	c := &edgedns.Client{Token: tok, Base: dnsAPIBase}
	ctx := context.Background()
	n := 0
	for i := len(journal) - 1; i >= 0; i-- {
		e := journal[i]
		if !e.Done {
			continue
		}
		n++
		st := e.Step
		switch {
		case st.Do == "create" && e.Created != "":
			fmt.Fprintf(stdout, "undo: delete %s %s %s\n", st.Name, st.After.Type, st.After.Content)
			if yes {
				err = c.DeleteRecord(ctx, st.Zone, e.Created)
			}
		case st.Do == "repoint" && st.Before != nil:
			fmt.Fprintf(stdout, "undo: point %s back at %s %s\n", st.Name, st.Before.Type, st.Before.Content)
			if yes {
				err = c.UpdateRecord(ctx, st.Zone, *st.Before)
			}
		}
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %s: %v (stopped; the rest is not undone)\n", st.Name, err)
			return 1
		}
	}
	if !yes {
		fmt.Fprintf(stdout, "Dry run: %d changes would be undone. Run again with --yes.\n", n)
		return 0
	}
	fmt.Fprintf(stdout, "%d changes undone.\n", n)
	return 0
}
