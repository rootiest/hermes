// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/probe"
)

// pages are what the status page reads from a heartbeat. /backup/<id>.json is not compared (it arrives with M1b).
var pages = []string{"/", "/problems", "/vitals", "/checks"}

func runProbe(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "show" && args[0] != "diff") {
		fmt.Fprintln(stderr, "usage: hermes probe show [scan flags] | hermes probe diff [-v] <old host:port> <new host:port>")
		return 2
	}
	if args[0] == "diff" {
		return runProbeDiff(args[1:], stdout, stderr)
	}
	var f scanFlags
	fs := flag.NewFlagSet("probe show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	f.register(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	snap, m, self, err := scan(context.Background(), &f, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	home, _ := os.UserHomeDir()
	promoted := false
	if m != nil && m.Hosts[self].PromotedMarker != "" {
		mk := m.Hosts[self].PromotedMarker
		if !filepath.IsAbs(mk) {
			mk = filepath.Join(home, mk)
		}
		_, e := os.Stat(mk)
		promoted = e == nil
	}
	online := "ok"
	if !probe.Online(context.Background(), nil) {
		online = "unhealthy"
	}
	fmt.Fprintf(stdout, "== /\n%s\n== /problems\n", online)
	for _, l := range probe.Problems(snap, probe.Rules{Self: self, Manifest: m, Promoted: promoted}) {
		fmt.Fprintln(stdout, l)
	}
	fmt.Fprintf(stdout, "== /vitals\nbeat %d\n", time.Now().Unix())
	for _, l := range probe.ReadVitals("/proc", "/sys", "/").Lines() {
		fmt.Fprintln(stdout, l)
	}
	return 0
}

func runProbeDiff(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("probe diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verbose := fs.Bool("v", false, "also print the vitals side by side")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		fmt.Fprintln(stderr, "usage: hermes probe diff [-v] <old host:port> <new host:port>")
		return 2
	}
	old, err := fetchPages(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", fs.Arg(0), err)
		return 1
	}
	nw, err := fetchPages(fs.Arg(1))
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", fs.Arg(1), err)
		return 1
	}
	diffs := diffPages(old, nw)
	if *verbose {
		fmt.Fprintf(stdout, "old vitals:\n%s\nnew vitals:\n%s\n", indent(old["/vitals"]), indent(nw["/vitals"]))
	}
	if len(diffs) == 0 {
		fmt.Fprintln(stdout, "no differences")
		return 0
	}
	for _, d := range diffs {
		fmt.Fprintln(stdout, d)
	}
	return 1
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n  ")
}

func fetchPages(addr string) (map[string]string, error) {
	out := map[string]string{}
	c := &http.Client{Timeout: 5 * time.Second}
	for _, p := range pages {
		resp, err := c.Get("http://" + addr + p)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s answered %s", p, resp.Status)
		}
		out[p] = string(b)
	}
	return out, nil
}

// vitalTolerance is how far a vital may differ between two samples taken a moment apart before it counts as a difference.
var vitalTolerance = map[string]float64{
	"mem_avail_pct": 5, "swap_used_pct": 5, "psi_some": 1, "psi_full": 1, "temp": 6, "load": 3, "disk_used_pct": 1,
}

// diffPages compares two sets of heartbeat pages and returns what differs. Clocks (the beat line) are ignored; the vitals must have the
// same keys and agree within a tolerance, since they are measured at different moments.
func diffPages(old, nw map[string]string) []string {
	var out []string
	if strings.TrimSpace(old["/"]) != strings.TrimSpace(nw["/"]) {
		out = append(out, fmt.Sprintf("/: old %q, new %q", strings.TrimSpace(old["/"]), strings.TrimSpace(nw["/"])))
	}
	for _, p := range []string{"/problems", "/checks"} {
		a, b := lineSet(old[p]), lineSet(nw[p])
		for _, l := range sortedKeys(a) {
			if !b[l] {
				out = append(out, fmt.Sprintf("%s: only in old: %s", p, l))
			}
		}
		for _, l := range sortedKeys(b) {
			if !a[l] {
				out = append(out, fmt.Sprintf("%s: only in new: %s", p, l))
			}
		}
	}
	ov, nv := vitalMap(old["/vitals"]), vitalMap(nw["/vitals"])
	for _, k := range sortedKeys2(ov) {
		nvv, ok := nv[k]
		if !ok {
			out = append(out, fmt.Sprintf("/vitals: %s only in old", k))
			continue
		}
		if tol, known := vitalTolerance[k]; known {
			if d := ov[k][0] - nvv[0]; d > tol || d < -tol {
				out = append(out, fmt.Sprintf("/vitals: %s differs: old %v, new %v", k, ov[k][0], nvv[0]))
			}
		}
	}
	for _, k := range sortedKeys2(nv) {
		if _, ok := ov[k]; !ok {
			out = append(out, fmt.Sprintf("/vitals: %s only in new", k))
		}
	}
	return out
}

func lineSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			m[l] = true
		}
	}
	return m
}

// vitalMap parses "key value [more]" lines (beat excluded) into key -> numbers.
func vitalMap(s string) map[string][]float64 {
	m := map[string][]float64{}
	for _, l := range strings.Split(s, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || f[0] == "beat" {
			continue
		}
		var nums []float64
		for _, x := range f[1:] {
			n, _ := strconv.ParseFloat(x, 64)
			nums = append(nums, n)
		}
		m[f[0]] = nums
	}
	return m
}

func sortedKeys(m map[string]bool) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

func sortedKeys2(m map[string][]float64) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}
