// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"io"
	"strconv"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func runManifest(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "sign" {
		return runManifestSign(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "verify" {
		return runManifestVerify(args[1:], stdout, stderr)
	}
	const manifestUsage = "usage: hermes manifest check <file> | hosts <file> | sign --key <ssh key> <file> | verify [--current <sig>] <file>"
	if len(args) > 0 && (isHelp(args[0]) || isHelp(args[len(args)-1])) {
		fmt.Fprintln(stdout, manifestUsage)
		return 0
	}
	if len(args) != 2 || (args[0] != "check" && args[0] != "hosts") {
		fmt.Fprintln(stderr, manifestUsage)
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
		// One line per host for scripts, in deploy order (deploy_order, then the rest by name): name, SSH alias, tailnet address, role, heartbeat
		// port (- when the host serves no heartbeat pages), its place in deploy_order (1 for the first; - when it is not listed), its platform (- for
		// the usual systemd service, haos for a Home Assistant OS add-on: docs/haos.md).
		names, listed := m.HostOrder()
		for i, n := range names {
			h := m.Hosts[n]
			pos := "-"
			if i < listed {
				pos = strconv.Itoa(i + 1)
			}
			alias := n
			if len(h.SSH) > 0 {
				alias = h.SSH[0]
			}
			hb := "-"
			if h.HeartbeatPort != 0 {
				hb = strconv.Itoa(h.HeartbeatPort)
			}
			platform := "-"
			if h.Platform != "" {
				platform = h.Platform
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", n, alias, h.Tailnet, h.Role, hb, pos, platform)
		}
		return 0
	}
	for _, n := range m.Lint() {
		fmt.Fprintf(stdout, "note: %s\n", n)
	}
	fmt.Fprintf(stdout, "ok: %d hosts, %d services\n", len(m.Hosts), len(m.Services))
	return 0
}
