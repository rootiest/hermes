// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"flag"
	"fmt"
	"io"

	"git.rootiest.dev/rootiest/hermes/internal/icons"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func runIcons(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintln(stderr, "usage: hermes icons check [--manifest FILE] [--json] <rootiest-icons checkout>")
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
	m, err := manifest.Load(*mf)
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
