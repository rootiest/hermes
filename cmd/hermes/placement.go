// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/placement"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// placementInterval is how often the daemon asks the marker hosts.
const placementInterval = 30 * time.Second

// startPlacement keeps this host's placement (docs/rollout/failover.md, M4a) when the manifest has failover groups. status serves GET /v1/placement; it is nil
// otherwise.
func startPlacement(ctx context.Context, m *manifest.Manifest, self, home string) (status func(context.Context) (any, error), closeFn func()) {
	if len(m.FailoverGroups) == 0 {
		return nil, func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("placement: %v; GET /v1/placement is off", err)
		return nil, func() {}
	}
	k := &placement.Keeper{Self: self, Manifest: m, Home: home, DB: db, Peer: httpPeer(m, &http.Client{Timeout: 5 * time.Second}), Logf: log.Printf,
		Copies: func(ctx context.Context, group string) (bool, error) {
			copies, err := fenceCopies(m, group, self, home, standbyDocker())(ctx)
			return len(copies) > 0, err
		},
		Decides: func(ctx context.Context) ([]string, error) { return decidedHere(ctx, m, self, db, time.Now()) }}
	go k.Run(ctx, placementInterval)
	return placementStatus(k, func(ctx context.Context) bool { return anyAnswers(ctx, internetTargets) }), func() { db.Close() }
}

// placementStatus answers GET /v1/placement: the placement, and, when the caller asks for it, whether this host sees the internet.
func placementStatus(k *placement.Keeper, internet func(context.Context) bool) func(context.Context) (any, error) {
	return func(ctx context.Context) (any, error) {
		v, err := k.View(ctx)
		if err == nil && api.InternetAsked(ctx) {
			online := internet(ctx)
			v.Internet = &online
		}
		return v, err
	}
}

// httpPeer asks a host's API for its placement and reads from the answer the marker of the group asked about, and its time. A host that answers
// with the markers of its groups (`markers`) is read by group; one that answers only with its single marker (a build from before group markers) is
// read by that, as it always was, but only for a group it is the first backup of, and the only one: its marker is then the group's.
func httpPeer(m *manifest.Manifest, c *http.Client) func(context.Context, string, string) (bool, time.Time, error) {
	return func(ctx context.Context, host, group string) (bool, time.Time, error) {
		gm, err := askMarker(ctx, m, c, host, group)
		return gm.Present, gm.Since, err
	}
}

// askView asks a host's API for its placement (GET /v1/placement); internet asks it too whether it sees the internet itself (a build from before the
// question answers without a word about it).
func askView(ctx context.Context, m *manifest.Manifest, c *http.Client, host string, internet bool) (placement.View, error) {
	var v placement.View
	url := peerBase(m.Hosts[host]) + "/v1/placement"
	if internet {
		url += "?internet=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return v, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return v, fmt.Errorf("answered %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v); err != nil {
		return v, fmt.Errorf("unreadable placement: %w", err)
	}
	if v.Host != host {
		return v, fmt.Errorf("its answer says nothing of its promoted marker (host %q)", v.Host)
	}
	return v, nil
}

// askMarker is httpPeer's question, with everything the host says of the marker.
func askMarker(ctx context.Context, m *manifest.Manifest, c *http.Client, host, group string) (placement.GroupMarker, error) {
	v, err := askView(ctx, m, c, host, false)
	if err != nil {
		return placement.GroupMarker{}, err
	}
	for _, gm := range v.Markers {
		if gm.Group == group {
			return gm, nil
		}
	}
	// a peer from before group markers has one marker, which is the group's only when it backs up that one group, as its first backup: it is not
	// read for a host the manifest has as the first backup of two, or for a later backup (fail static: the recorded owner stands)
	if bs := m.FailoverGroups[group].Backups; len(v.Markers) == 0 && v.Marker != nil && len(bs) > 0 && bs[0] == host && firstBackupOf(m, host) <= 1 {
		return placement.GroupMarker{Group: group, Present: v.Marker.Present}, nil
	}
	return placement.GroupMarker{}, fmt.Errorf("its answer says nothing of the promoted marker of group %s (host %q)", group, v.Host)
}

// firstBackupOf is how many groups (drill groups aside) the host is the first backup of.
func firstBackupOf(m *manifest.Manifest, host string) int {
	n := 0
	for _, g := range m.FailoverGroups {
		if !g.Drill && len(g.Backups) > 0 && g.Backups[0] == host {
			n++
		}
	}
	return n
}

const placementUsage = `Usage: hermes placement [--json] [--manifest file] [--host name] [--state file]

Who serves each failover group, as this host last heard it (docs/rollout/failover.md): a group is served by its home unless its first backup has its
promoted marker. Read-only.
`

func runPlacement(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("placement", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, placementUsage) }
	manifestPath := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	host := fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	asJSON := fs.Bool("json", false, "print the view as JSON (what GET /v1/placement answers)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	_, _, v, err := recordedPlacement(*manifestPath, *host, *statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(v)
		return 0
	}
	printPlacement(stdout, v)
	return 0
}

// recordedPlacement is the placement this host last recorded (read-only, as `hermes placement` shows it), with the manifest and this host's
// name. manifestPath and host may be empty: the host's own are found.
func recordedPlacement(manifestPath, host, statePath string) (*manifest.Manifest, string, *placement.View, error) {
	mp := manifestPath
	if mp == "" {
		if mp = defaultManifestPath(); mp == "" {
			return nil, "", nil, fmt.Errorf("no manifest found (looked in %v); use --manifest", manifestSearch())
		}
	}
	m, err := loadManifest(mp)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		return nil, "", nil, err
	}
	self := host
	if self == "" {
		if self = catalog.Self(m); self == "" {
			return nil, "", nil, errors.New("this host's tailnet address is not in the manifest; use --host")
		}
	}
	if _, ok := m.Hosts[self]; !ok {
		return nil, "", nil, fmt.Errorf("host %q is not in the manifest", self)
	}
	if len(m.FailoverGroups) == 0 {
		return nil, "", nil, errors.New("the manifest has no failover_groups")
	}
	if _, err := os.Stat(statePath); err != nil {
		return nil, "", nil, fmt.Errorf("no state database at %s: the daemon has not recorded a placement yet", statePath)
	}
	db, err := state.Open(statePath)
	if err != nil {
		return nil, "", nil, err
	}
	defer db.Close()
	home, _ := os.UserHomeDir()
	v, err := (&placement.Keeper{Self: self, Manifest: m, Home: home, DB: db}).View(context.Background())
	if err != nil {
		return nil, "", nil, err
	}
	return m, self, v, nil
}

func printPlacement(w io.Writer, v *placement.View) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "GROUP\tSERVED BY\tHOME\tBACKUPS\tDECIDER\tEPOCH\tSINCE\tWHY")
	for _, g := range v.Groups {
		owner, since := g.Owner, "-"
		switch {
		case owner == "":
			owner = "unknown"
		case g.Promoted:
			owner += " (promoted)"
		}
		if !g.Since.IsZero() {
			since = g.Since.Format("2006-01-02 15:04 UTC")
		}
		why := g.Reason
		if g.Stale && !g.Heard.IsZero() {
			why += fmt.Sprintf(" (last heard %s ago)", v.TakenAt.Sub(g.Heard).Round(time.Second))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", g.Name, owner, g.Home, strings.Join(g.Backups, ", "), g.Decider, g.Epoch, since, why)
	}
	tw.Flush()
	fmt.Fprintln(w)
	for _, g := range v.Groups {
		var ids, adopted []string
		for _, s := range g.Services {
			if s.Adopted {
				adopted = append(adopted, s.ID)
			} else {
				ids = append(ids, s.ID)
			}
		}
		line := fmt.Sprintf("%s: %s", g.Name, strings.Join(ids, ", "))
		if len(ids) == 0 {
			line = g.Name + ": (no services named)"
		}
		if len(adopted) > 0 {
			line += fmt.Sprintf("; adopted: %s", strings.Join(adopted, ", "))
		}
		fmt.Fprintln(w, line)
	}
	for _, u := range v.Uncovered {
		fmt.Fprintf(w, "uncovered: %s (it would join group %s, but has no copy on its first backup)\n", u.ID, u.Candidate)
	}
}
