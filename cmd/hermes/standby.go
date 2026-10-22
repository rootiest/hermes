// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// standbyChecker is the readiness check of a group on its first backup, over the real Docker, compose, disk, replica records, home and crontab
// (docs/m4.md, "The standby readiness check"). db may be nil: the standby copies' freshness is then not judged.
func standbyChecker(m *manifest.Manifest, group, self, home string, db *state.DB) *standby.Checker {
	c := &standby.Checker{M: m, Group: group, Self: self, Home: home, Docker: dockeract.New(dockeract.DefaultSocket),
		Compose: standby.ComposeCLI, FreeBytes: standby.FreeBytes, Crontab: execCrontab{}.Read}
	if db != nil {
		c.Refreshed = func(ctx context.Context, service string) (time.Time, time.Duration, bool, error) {
			every := defaultReplicaEvery
			if s := m.Services[service].Replica; s != nil && s.Schedule != "" {
				if sc, err := schedule.Parse(s.Schedule); err == nil {
					if d, ok := sc.Every(); ok {
						every = d
					}
				}
			}
			runs, err := db.ReplicaRuns(ctx, service, "", time.Now().Add(-7*24*time.Hour), 200)
			if err != nil {
				return time.Time{}, every, false, err
			}
			for _, r := range runs { // newest first: a run that installed the copy (or found it already current)
				if r.Verdict == "installed" {
					return r.Finished, every, true, nil
				}
			}
			return time.Time{}, every, false, nil
		}
	}
	if g, ok := m.FailoverGroups[group]; ok {
		c.HomeImages = homeImages(m, g.Home, group)
	}
	return c
}

// homeImages asks the group's home which image each of the group's services runs (its /v1/services, the catalog's view of what is running): the
// image reference and its ID, so the backup can tell that it holds another one.
func homeImages(m *manifest.Manifest, home, group string) func(context.Context) (map[string]string, error) {
	return func(ctx context.Context) (map[string]string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerBase(m.Hosts[home])+"/v1/services", nil)
		if err != nil {
			return nil, err
		}
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s answered %s", home, resp.Status)
		}
		var svcs []catalog.Service
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&svcs); err != nil {
			return nil, err
		}
		inGroup := map[string]bool{}
		for _, id := range m.GroupServices(group) {
			inGroup[id] = true
		}
		out := map[string]string{}
		for _, s := range svcs {
			if !inGroup[s.ID] {
				continue
			}
			for _, ct := range s.Containers {
				if ct.Image != "" && ct.ImageID != "" && !strings.HasPrefix(ct.Image, "sha256:") { // a container started by image ID has no reference to compare
					out[standby.Normalize(ct.Image)] = ct.ImageID
				}
			}
		}
		return out, nil
	}
}

// loadManifestAndSelf is the manifest (this host's by default, validated) and this host's name in it; a non-zero code says why not.
func loadManifestAndSelf(path, host string, stderr io.Writer) (*manifest.Manifest, string, int) {
	if path == "" {
		path = defaultManifestPath()
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return nil, "", 1
	}
	if host == "" {
		if host = catalog.Self(m); host == "" {
			fmt.Fprintln(stderr, "hermes: this host is not in the manifest (use --host)")
			return nil, "", 1
		}
	}
	return m, host, 0
}

const checkStandbyUsage = "usage: hermes failover check-standby [--json] [--manifest FILE] [--host H] [--state FILE] <group>   (on the group's first backup)"

// failoverCheckStandby is `hermes failover check-standby <group>`: whether this backup can start the group's services, before it has to. Read-only;
// exit 1 when something fails (warnings do not).
func failoverCheckStandby(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover check-standby", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, checkStandbyUsage)
		return 2
	}
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	home, _ := os.UserHomeDir()
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	rep, err := standbyChecker(m, fs.Arg(0), self, home, db).Run(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "SERVICE\tCHECK\tRESULT\tDETAIL")
		for _, r := range rep.Results {
			svc := r.Service
			if svc == "" {
				svc = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", svc, r.Check, strings.ToUpper(string(r.Status)), r.Detail)
		}
		tw.Flush()
		fmt.Fprintf(stdout, "\ngroup %s on %s: %d failed, %d warnings\n", rep.Group, rep.Host, len(rep.With(standby.Fail)), len(rep.With(standby.Warn)))
	}
	if !rep.Ready() {
		return 1
	}
	return 0
}

// standbyReporter is the promote plan's first step: it makes the check, records what it found and tells a person, and never stops the promotion (a
// promotion with a known gap beats none: docs/m4.md). What it names is what the plan is about to meet. run is the check.
func standbyReporter(run func(context.Context) (standby.Report, error), group, self string, notify func(title, body string, critical bool)) func(context.Context) {
	return func(ctx context.Context) {
		rep, err := run(ctx)
		if err != nil {
			log.Printf("standby: group %s: the readiness check could not run: %v", group, err)
			return
		}
		sum := rep.Summary()
		if sum == "" {
			log.Printf("standby: group %s: ready to promote", group)
			return
		}
		log.Printf("standby: group %s is not fully ready to promote:\n%s", group, sum)
		title := fmt.Sprintf("%s may not be able to start every service of group %s", self, group)
		notify(title, sum+"\n\nThe promotion goes on: a promotion with a known gap beats none. `hermes failover check-standby "+group+"` shows the table.", len(rep.With(standby.Fail)) > 0)
	}
}
