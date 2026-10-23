// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
)

// A hold is a person in charge of a failover group (docs/flip.md, step 4): while the decider finds the group's hold file, its policy promotes
// nothing, fails nothing back and asks nothing, as it did for a pool someone disabled in Cloudflare. The file is on the decider, which reads it
// every run.

// holdPath is a group's hold file (a variable for the tests).
var holdPath = func(group string) string { return filepath.Join(dataDir(), "failover-hold-"+group+".json") }

type hold struct {
	Why string    `json:"why"`
	At  time.Time `json:"at"`
}

// readHold is the group's hold, if there is one. A file that cannot be read is a hold all the same: someone meant one.
func readHold(group string) (hold, bool) {
	b, err := os.ReadFile(holdPath(group))
	if err != nil {
		return hold{}, !os.IsNotExist(err)
	}
	var h hold
	if json.Unmarshal(b, &h) != nil {
		h.Why = "(an unreadable hold file)"
	}
	return h, true
}

// holdDecider loads the host's manifest and checks the group is one this host decides (a hold anywhere else is read by no one).
func holdDecider(group string, stderr io.Writer) bool {
	mp := defaultManifestPath()
	if mp == "" {
		fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v)\n", manifestSearch())
		return false
	}
	m, err := loadManifest(mp)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return false
	}
	if _, ok := m.FailoverGroups[group]; !ok {
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return false
	}
	if self, d := catalog.Self(m), m.Decider(group); self != d {
		fmt.Fprintf(stderr, "hermes: group %s is decided by %s, not this host (%s): hold it there\n", group, d, self)
		return false
	}
	return true
}

// failoverHold is `hermes failover hold <group> <why...>`.
func failoverHold(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		fmt.Fprintln(stderr, "usage: hermes failover hold <group> <why...>   (on the group's decider)")
		return 2
	}
	group, why := args[0], strings.Join(args[1:], " ")
	if !holdDecider(group, stderr) {
		return 1
	}
	b, _ := json.Marshal(hold{Why: why, At: time.Now().UTC()})
	p := holdPath(group)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if err := os.WriteFile(p+".tmp", b, 0o644); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "group %s is held: nothing is promoted or failed back until `hermes failover release %s` (%s)\n", group, group, why)
	return 0
}

// failoverRelease is `hermes failover release <group>`.
func failoverRelease(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: hermes failover release <group>   (on the group's decider)")
		return 2
	}
	group := args[0]
	if !holdDecider(group, stderr) {
		return 1
	}
	h, held := readHold(group)
	if !held {
		fmt.Fprintf(stdout, "group %s is not held\n", group)
		return 0
	}
	if err := os.Remove(holdPath(group)); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "group %s is released (it was held since %s: %s); the decider counts afresh from its next run\n", group, h.At.Format("2006-01-02 15:04 UTC"), h.Why)
	return 0
}
