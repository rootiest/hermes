// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Command hermes is the per-host agent for the Rootiest servers.
package main

import (
	"fmt"
	"io"
	"os"
)

// version is stamped at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "version", "--version":
		fmt.Fprintln(stdout, "hermes", version)
		return 0
	case "manifest":
		return runManifest(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	}
	fmt.Fprintf(stderr, "hermes: unknown command %q\n\n", args[0])
	usage(stderr)
	return 2
}

func usage(w io.Writer) {
	fmt.Fprint(w, `hermes: per-host agent for the Rootiest servers

Usage: hermes <command>

Commands:
  version                    print the version
  manifest check <file>      validate a manifest (exit 1 and list every problem if it is not valid)
  help                       print this help

More commands arrive with each milestone (see docs/design.md, section 12).
`)
}
