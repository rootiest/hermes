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

	"git.rootiest.dev/rootiest/hermes/internal/edgedns"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const dnsUsage = "usage: hermes dns plan [--json] [--manifest FILE] [--state FILE]   (read-only: the zones against the manifest's dns section)\n" +
	"       hermes dns live [--manifest FILE] [--state FILE] [target ...]   (read-only: what the live targets' decider sees and would decide)\n" +
	"       hermes dns apply [--yes] [--only NAME,...] [--allow-moves] [--manifest FILE] [--state FILE]   (a dry run without --yes)\n" +
	"       hermes dns apply --restore JOURNAL [--yes]   (undo an apply)"

// runDNS is `hermes dns ...` (docs/flip.md).
func runDNS(args []string, stdout, stderr io.Writer) int {
	switch {
	case len(args) > 0 && args[0] == "plan":
		return dnsPlan(args[1:], stdout, stderr)
	case len(args) > 0 && args[0] == "live":
		return dnsLive(args[1:], stdout, stderr)
	case len(args) > 0 && args[0] == "apply":
		return dnsApply(args[1:], stdout, stderr)
	}
	fmt.Fprintln(stderr, dnsUsage)
	return 2
}

// dnsToken is the Cloudflare DNS token: HERMES_CF_DNS_TOKEN when set (a workstation), else the host's file (the manifest's dns.token).
func dnsToken(m *manifest.Manifest, home string) (string, error) {
	if t := strings.TrimSpace(os.Getenv("HERMES_CF_DNS_TOKEN")); t != "" {
		return t, nil
	}
	p := m.DNS.DNSTokenPath()
	if !filepath.IsAbs(p) {
		p = filepath.Join(home, p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("the DNS token: %w (or set HERMES_CF_DNS_TOKEN)", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// dnsPlan is `hermes dns plan`: what each target and name needs, from what the zones hold now. It changes nothing.
func dnsPlan(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dns plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	statePath := fs.String("state", defaultStatePath(), "state database (for the groups' owners; their homes when it is not there)")
	asJSON := fs.Bool("json", false, "print the plan as JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, dnsUsage)
		return 2
	}
	_, zones, wants, _, code := dnsLoad(*mp, *statePath, stderr)
	if code != 0 {
		return code
	}
	plan := edgedns.Plan(zones, wants)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(plan)
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tWANT\tNOW\tACTION")
	counts := map[string]int{}
	for _, it := range plan {
		counts[it.Action]++
		name := it.Name
		if it.Target {
			name += " (target)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, it.Want, it.Now, strings.ToUpper(it.Action))
	}
	tw.Flush()
	fmt.Fprintf(stdout, "\n%d names: %d ok, %d to create, %d to repoint, %d under a load balancer, %d in no zone the token sees. Nothing was changed.\n",
		len(plan), counts[edgedns.OK], counts[edgedns.Create], counts[edgedns.Repoint], counts[edgedns.Balanced], counts[edgedns.NoZone])
	return 0
}

// dnsLoad is what plan and apply start from: the manifest (validated, with a dns section), the zones the token sees, what the manifest wants (a
// group's target at its owner now, from the state database, or its home), and the token. A nonzero code has been explained on stderr.
func dnsLoad(manifestPath, statePath string, stderr io.Writer) (*manifest.Manifest, []edgedns.Zone, []edgedns.Want, string, int) {
	if manifestPath == "" {
		manifestPath = defaultManifestPath()
	}
	m, err := loadManifest(manifestPath)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return nil, nil, nil, "", 1
	}
	if m.DNS == nil {
		fmt.Fprintln(stderr, "hermes: the manifest has no dns section")
		return nil, nil, nil, "", 1
	}
	home, _ := os.UserHomeDir()
	tok, err := dnsToken(m, home)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return nil, nil, nil, "", 1
	}
	owners := map[string]string{}
	if _, err := os.Stat(statePath); err == nil {
		if db, err := state.Open(statePath); err == nil {
			if places, err := db.Placements(context.Background()); err == nil {
				for g, p := range places {
					owners[g] = p.Owner
				}
			}
			db.Close()
		}
	}
	owner := func(g string) string {
		if o := owners[g]; o != "" {
			return o
		}
		return m.FailoverGroups[g].Home
	}
	wants, err := edgedns.Wants(m, owner)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return nil, nil, nil, "", 1
	}
	zones, err := (&edgedns.Client{Token: tok, Base: dnsAPIBase}).Zones(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return nil, nil, nil, "", 1
	}
	return m, zones, wants, tok, 0
}

// dnsAPIBase is Cloudflare's API for plan and apply ("": the real one; a variable for the tests).
var dnsAPIBase = ""
