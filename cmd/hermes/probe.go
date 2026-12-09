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

	"git.rootiest.dev/rootiest/hermes/internal/probe"
)

func runProbe(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "net" {
		return runProbeNet(args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "show" {
		fmt.Fprintln(stderr, "usage: hermes probe show [scan flags] | hermes probe net [--json] [--speed]")
		return 2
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
	rules := probe.Rules{Self: self, Manifest: m, Promoted: promoted}
	if m != nil {
		rules.GroupPromoted = probe.GroupPromotedFunc(m, self, home)
	}
	for _, l := range probe.Problems(snap, rules) {
		fmt.Fprintln(stdout, l)
	}
	fmt.Fprintf(stdout, "== /vitals\nbeat %d\n", time.Now().Unix())
	for _, l := range probe.ReadVitals("/proc", "/sys", "/").Lines() {
		fmt.Fprintln(stdout, l)
	}
	return 0
}
