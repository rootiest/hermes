// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/jobs"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const jobUsage = `usage:
  hermes job run [--state FILE] <name> -- <command> [args...]
        run a cron job and record that it ran and how it exited. The command runs unchanged (input, output and exit code pass through); a failure
        to record only prints a warning. Put it in front of the command in the crontab line, or use ~/.local/share/hermes/hermes-job, which runs the
        command plainly if Hermes is not there.
  hermes job list [--state FILE]
        the jobs Hermes has seen: last run, exit code, last success

The job's name is a lowercase word, as in the manifest's hosts.<name>.jobs. Docs: docs/tasks.md.
`

func runJob(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, jobUsage)
		return 2
	}
	switch args[0] {
	case "run":
		return jobRun(args[1:], stderr)
	case "list":
		return jobList(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, jobUsage)
		return 0
	}
	fmt.Fprintf(stderr, "hermes job: unknown subcommand %q\n\n%s", args[0], jobUsage)
	return 2
}

func jobRun(args []string, stderr io.Writer) int {
	// Everything after the first "--" is the command, untouched; what comes before is ours.
	var head, command []string
	for i, a := range args {
		if a == "--" {
			head, command = args[:i], args[i+1:]
			break
		}
	}
	fs := flag.NewFlagSet("job run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", defaultStatePath(), "state database")
	if command == nil {
		head = args
	}
	if err := fs.Parse(head); err != nil {
		return 2
	}
	if command == nil {
		fmt.Fprintf(stderr, "hermes job run: no `--` and command\n\n%s", jobUsage)
		return 2
	}
	if fs.NArg() != 1 || len(command) == 0 || !jobs.NameRE.MatchString(fs.Arg(0)) {
		fmt.Fprintf(stderr, "hermes job run: want exactly one job name (lowercase letters, digits and -), then -- and a command\n\n%s", jobUsage)
		return 2
	}
	if until, paused := jobs.Paused(jobs.PauseDir(dataDir()), fs.Arg(0), time.Now()); paused {
		// another part of Hermes has the job's data (a failback): not run, and not a failure
		fmt.Fprintf(stderr, "hermes job %s: paused until %s; not run\n", fs.Arg(0), until.Format(time.RFC3339))
		return 0
	}
	var rec jobs.Recorder
	if db, err := state.Open(*statePath); err != nil {
		fmt.Fprintf(stderr, "hermes job %s: not recording (the command still runs): %v\n", fs.Arg(0), err)
	} else {
		defer db.Close()
		rec = db
	}
	return jobs.Run(context.Background(), rec, fs.Arg(0), command, os.Stdin, os.Stdout, stderr, nil)
}

func jobList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", defaultStatePath(), "state database")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if _, err := os.Stat(*statePath); err != nil {
		fmt.Fprintf(stderr, "hermes: no state database at %s: no job has been seen yet\n", *statePath)
		return 1
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	list, err := db.Jobs(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "JOB\tLAST RUN\tEXIT\tLAST OK\tRUNS\tSEEN SINCE")
	at := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.Format("2006-01-02 15:04 UTC")
	}
	for _, j := range list {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%d\t%s\n", j.Name, at(j.LastFinished), j.LastExit, at(j.LastOK), j.Runs, at(j.FirstSeen))
	}
	tw.Flush()
	return 0
}
