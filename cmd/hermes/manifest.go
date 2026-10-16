// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"io"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func runManifest(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "check" {
		fmt.Fprintln(stderr, "usage: hermes manifest check <file>")
		return 2
	}
	m, err := manifest.Load(args[1])
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if err := m.Validate(); err != nil {
		fmt.Fprintf(stderr, "hermes: %s is not valid: %v\n", args[1], err)
		return 1
	}
	for _, n := range m.Lint() {
		fmt.Fprintf(stdout, "note: %s\n", n)
	}
	fmt.Fprintf(stdout, "ok: %d hosts, %d services\n", len(m.Hosts), len(m.Services))
	return 0
}
