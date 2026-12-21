// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/docs"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const docsUsage = `Usage: hermes docs --manifest file --out dir [--from host] [--check]

Writes the estate's reference files (hosts.md, services.md, containers.md) into dir, from the manifest and the fleet view of one host's API
(docs/rollout/generated-docs.md, M6a). Run it where the API answers a device: the workstation. It reads the fleet from --from, or else from the witness and then each
other host in turn, and refuses to write when a host's view is missing or old (a Home Assistant OS host has none, and is described from the
manifest), when the hosts run different manifests, or when the manifest given is not the one they run. --check writes nothing and exits 1 when a file in dir differs from what would be written.
`

// fleetURL is where a host's fleet view is read (tests point it elsewhere).
var fleetURL = func(h manifest.Host) string {
	return "http://" + net.JoinHostPort(h.Tailnet, strconv.Itoa(api.DefaultPort)) + "/v1/fleet"
}

func runDocs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("docs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, docsUsage) }
	manifestPath := fs.String("manifest", "", "the deployed manifest (rootiest-infra's manifest/manifest.yaml; default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	out := fs.String("out", "", "the directory the files go in")
	from := fs.String("from", "", "the host whose fleet view is read (default: the witness, then the others)")
	check := fs.Bool("check", false, "write nothing; exit 1 when a file differs from what would be written")
	timeout := fs.Duration("timeout", 15*time.Second, "how long to wait for one host's answer")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *out == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	if *manifestPath == "" {
		if *manifestPath = defaultManifestPath(); *manifestPath == "" {
			fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v); use --manifest\n", manifestSearch())
			return 2
		}
	}
	m, err := manifest.Load(*manifestPath)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", *manifestPath, err)
		return 1
	}
	order, err := docsSources(m, *from)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 2
	}
	fleet, err := readFleet(m, order, &http.Client{Timeout: *timeout}, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	files, notes, err := docs.Render(docs.Input{Manifest: m, ManifestSHA256: fileSHA256(*manifestPath), Fleet: fleet})
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	for _, n := range notes {
		fmt.Fprintf(stderr, "note: %s\n", n)
	}
	if *check {
		return checkDocs(*out, files, stdout)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	for _, name := range docs.Files {
		path := filepath.Join(*out, name)
		if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, files[name]) {
			fmt.Fprintf(stdout, "unchanged %s\n", path)
			continue
		}
		if err := writeAtomic(path, files[name]); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote %s\n", path)
	}
	return 0
}

// docsSources are the hosts asked for the fleet view, in order: the one named, or the witness and then the others by name.
func docsSources(m *manifest.Manifest, from string) ([]string, error) {
	if from != "" {
		if _, ok := m.Hosts[from]; !ok {
			return nil, fmt.Errorf("host %q is not in the manifest", from)
		}
		return []string{from}, nil
	}
	var order, rest []string
	for _, h := range sortedHostNames(m) {
		if !m.Hosts[h].ServesAPI() {
			continue // it has no fleet view to give
		}
		if m.Hosts[h].Role == manifest.RoleWitness {
			order = append(order, h)
		} else {
			rest = append(rest, h)
		}
	}
	return append(order, rest...), nil
}

func sortedHostNames(m *manifest.Manifest) []string {
	names := make([]string, 0, len(m.Hosts))
	for n := range m.Hosts {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// readFleet asks each host in order for its fleet view and returns the first answer.
func readFleet(m *manifest.Manifest, order []string, c *http.Client, stderr io.Writer) ([]api.HostEntry, error) {
	var errs []error
	for _, h := range order {
		fleet, err := fetchFleet(c, fleetURL(m.Hosts[h]))
		if err == nil {
			return fleet, nil
		}
		fmt.Fprintf(stderr, "note: %s: %v\n", h, err)
		errs = append(errs, fmt.Errorf("%s: %w", h, err))
	}
	return nil, fmt.Errorf("no host gave its fleet view: %w", errors.Join(errs...))
}

func fetchFleet(c *http.Client, url string) ([]api.HostEntry, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("answered %s", resp.Status)
	}
	var v struct {
		Hosts []api.HostEntry `json:"hosts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return nil, fmt.Errorf("unreadable fleet view: %w", err)
	}
	return v.Hosts, nil
}

// checkDocs says, per file, whether the one in dir is what would be written; 1 when any is not.
func checkDocs(dir string, files map[string][]byte, stdout io.Writer) int {
	rc := 0
	for _, name := range docs.Files {
		path := filepath.Join(dir, name)
		old, err := os.ReadFile(path)
		switch {
		case err != nil:
			fmt.Fprintf(stdout, "missing %s\n", path)
			rc = 1
		case !bytes.Equal(old, files[name]):
			fmt.Fprintf(stdout, "stale %s\n", path)
			rc = 1
		default:
			fmt.Fprintf(stdout, "current %s\n", path)
		}
	}
	return rc
}

// writeAtomic writes through a temporary file in the same directory, so a reader never sees half a file.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
