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
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/probe"
)

func runProbe(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "show" && args[0] != "diff") {
		fmt.Fprintln(stderr, "usage: hermes probe show [scan flags] | hermes probe diff [-v] <old host:port> <new host:port>")
		return 2
	}
	if args[0] == "diff" {
		return runProbeDiff(args[1:], stdout, stderr)
	}
	var f scanFlags
	fs := flag.NewFlagSet("probe show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	f.register(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	snap, m, self, err := scan(context.Background(), &f, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	home, _ := os.UserHomeDir()
	promoted := false
	if m != nil && m.Hosts[self].PromotedMarker != "" {
		mk := m.Hosts[self].PromotedMarker
		if !filepath.IsAbs(mk) {
			mk = filepath.Join(home, mk)
		}
		_, e := os.Stat(mk)
		promoted = e == nil
	}
	online := "ok"
	if !probe.Online(context.Background(), nil) {
		online = "unhealthy"
	}
	fmt.Fprintf(stdout, "== /\n%s\n== /problems\n", online)
	for _, l := range probe.Problems(snap, probe.Rules{Self: self, Manifest: m, Promoted: promoted}) {
		fmt.Fprintln(stdout, l)
	}
	fmt.Fprintf(stdout, "== /vitals\nbeat %d\n", time.Now().Unix())
	for _, l := range probe.ReadVitals("/proc", "/sys", "/").Lines() {
		fmt.Fprintln(stdout, l)
	}
	return 0
}

func runProbeDiff(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("probe diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verbose := fs.Bool("v", false, "also print the vitals side by side")
	backups := fs.String("backups", "", "comma-separated backup report ids to compare as well (/backup/<id>.json)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		fmt.Fprintln(stderr, "usage: hermes probe diff [-v] <old host:port> <new host:port>")
		return 2
	}
	var ids []string
	for _, id := range strings.Split(*backups, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	old, err := probe.Fetch(fs.Arg(0), ids...)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", fs.Arg(0), err)
		return 1
	}
	nw, err := probe.Fetch(fs.Arg(1), ids...)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", fs.Arg(1), err)
		return 1
	}
	diffs := probe.Diff(old, nw)
	if *verbose {
		fmt.Fprintf(stdout, "old vitals:\n%s\nnew vitals:\n%s\n", indent(old["/vitals"]), indent(nw["/vitals"]))
	}
	if len(diffs) == 0 {
		fmt.Fprintln(stdout, "no differences")
		return 0
	}
	for _, d := range diffs {
		fmt.Fprintln(stdout, d)
	}
	return 1
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n  ")
}
