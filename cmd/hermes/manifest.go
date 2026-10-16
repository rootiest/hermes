// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"io"
	"sort"
	"strconv"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func runManifest(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || (args[0] != "check" && args[0] != "hosts") {
		fmt.Fprintln(stderr, "usage: hermes manifest check <file> | hermes manifest hosts <file>")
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
	if args[0] == "hosts" {
		// One line per host for scripts: name, SSH alias, tailnet address, role, heartbeat port (- when the host serves no heartbeat pages). Sorted by name.
		names := make([]string, 0, len(m.Hosts))
		for n := range m.Hosts {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			h := m.Hosts[n]
			alias := n
			if len(h.SSH) > 0 {
				alias = h.SSH[0]
			}
			hb := "-"
			if h.HeartbeatPort != 0 {
				hb = strconv.Itoa(h.HeartbeatPort)
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\n", n, alias, h.Tailnet, h.Role, hb)
		}
		return 0
	}
	for _, n := range m.Lint() {
		fmt.Fprintf(stdout, "note: %s\n", n)
	}
	fmt.Fprintf(stdout, "ok: %d hosts, %d services\n", len(m.Hosts), len(m.Services))
	return 0
}
