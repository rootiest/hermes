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
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

type scanFlags struct {
	manifest string
	host     string
	docker   string
	json     bool
	all      bool
}

func (f *scanFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.manifest, "manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml, if one exists)")
	fs.StringVar(&f.host, "host", "", "this host's name in the manifest (default: found from the tailnet address)")
	fs.StringVar(&f.docker, "docker", catalog.DefaultSocket, "Docker socket")
	fs.BoolVar(&f.json, "json", false, "print JSON")
	fs.BoolVar(&f.all, "all", false, "include unmanaged containers, CI job containers and info-level findings")
}

// scan loads the manifest (if any), identifies this host and takes a snapshot.
func scan(ctx context.Context, f *scanFlags, stderr io.Writer) (*catalog.Snapshot, *manifest.Manifest, string, error) {
	var m *manifest.Manifest
	path := f.manifest
	if path == "" {
		path = defaultManifestPath()
	}
	if path != "" {
		var err error
		if m, err = manifest.Load(path); err != nil {
			return nil, nil, "", err
		}
		if err := m.Validate(); err != nil {
			return nil, nil, "", fmt.Errorf("%s is not valid: %w", path, err)
		}
	}
	self := f.host
	if self == "" && m != nil {
		if self = catalog.Self(m); self == "" {
			fmt.Fprintln(stderr, "hermes: this host's tailnet address is not in the manifest; use --host to say which host this is")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	snap, err := catalog.Collect(ctx, catalog.NewDocker(f.docker), catalog.Options{
		Self: self, Home: home, Manifest: m, Version: version, Memory: true, Units: unitsOf(m, self),
	})
	return snap, m, self, err
}

func runCatalog(args []string, stdout, stderr io.Writer) int {
	var f scanFlags
	fs := flag.NewFlagSet("catalog", flag.ContinueOnError)
	fs.SetOutput(stderr)
	f.register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	snap, _, _, err := scan(context.Background(), &f, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if f.json {
		return printJSON(stdout, stderr, snap)
	}
	renderCatalog(stdout, snap, f.all)
	return 0
}

func runDrift(args []string, stdout, stderr io.Writer) int {
	var f scanFlags
	fs := flag.NewFlagSet("drift", flag.ContinueOnError)
	fs.SetOutput(stderr)
	f.register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	snap, m, self, err := scan(context.Background(), &f, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	ds := catalog.Drifts(snap, m, self)
	if !f.all {
		kept := ds[:0:0]
		for _, d := range ds {
			if d.Severity != catalog.Info {
				kept = append(kept, d)
			}
		}
		ds = kept
	}
	failed := false
	for _, d := range ds {
		if d.Severity == catalog.Error {
			failed = true
		}
	}
	if f.json {
		if ds == nil {
			ds = []catalog.Drift{}
		}
		if code := printJSON(stdout, stderr, ds); code != 0 {
			return code
		}
	} else {
		renderDrift(stdout, ds)
	}
	if failed {
		return 1
	}
	return 0
}

func printJSON(stdout, stderr io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	return 0
}

func renderCatalog(w io.Writer, s *catalog.Snapshot, all bool) {
	h := s.Host
	name := h.Hostname
	if h.Name != "" {
		name = h.Name + " (" + h.Hostname + ")"
	}
	fmt.Fprintf(w, "%s: %d CPUs, memory %d of %d MB free, disk %.1f of %.1f GB free, load %.2f, up %s, docker %s\n\n",
		name, h.CPUs, h.MemAvailMB, h.MemTotalMB, h.DiskFreeGB, h.DiskTotalGB, h.Load[0], (time.Duration(h.UptimeSeconds) * time.Second).String(), h.DockerVersion)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICE\tROLE\tDECLARED\tUP\tMEMORY\tNOTES")
	for _, svc := range s.Services {
		var up, total int
		var mem uint64
		var ephemeral int
		for _, c := range svc.Containers {
			if c.Ephemeral {
				ephemeral++
				continue
			}
			total++
			if c.Running() {
				up++
				mem += c.MemBytes
			}
		}
		if total == 0 || (!all && !svc.Compose && !svc.Declared) {
			continue
		}
		var notes []string
		if !svc.Compose {
			notes = append(notes, "not Compose")
		}
		if svc.Group != "" {
			notes = append(notes, "group "+svc.Group)
		}
		fmt.Fprintf(tw, "%s\t%s\t%v\t%d/%d\t%s\t%s\n", svc.ID, dash(svc.Role), svc.Declared, up, total, megabytes(mem), strings.Join(notes, ", "))
	}
	tw.Flush()
}

func renderDrift(w io.Writer, ds []catalog.Drift) {
	if len(ds) == 0 {
		fmt.Fprintln(w, "no drift")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, d := range ds {
		who := d.Service
		if d.Container != "" && d.Container != d.Service {
			who += "/" + d.Container
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", strings.ToUpper(string(d.Severity)), d.Code, who, d.Message)
	}
	tw.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func megabytes(b uint64) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%d MB", b>>20)
}

// unitsOf returns the systemd units the manifest wants watched on host self.
func unitsOf(m *manifest.Manifest, self string) []string {
	if m == nil || self == "" {
		return nil
	}
	return m.Hosts[self].Units
}
