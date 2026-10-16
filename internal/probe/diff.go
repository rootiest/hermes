// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Pages are what the status page reads from a heartbeat. /backup/<id>.json is not compared (it arrives with M1b).
var Pages = []string{"/", "/problems", "/vitals", "/checks"}

// Fetch GETs every page from a heartbeat ("host:port"), and the backup reports with the given ids (keyed "/backup/<id>.json"). A backup
// report that answers 404 is simply absent from the result, so Diff can say which side has it.
func Fetch(addr string, backups ...string) (map[string]string, error) {
	out := map[string]string{}
	c := &http.Client{Timeout: 5 * time.Second}
	pages := append([]string(nil), Pages...)
	for _, id := range backups {
		pages = append(pages, "/backup/"+id+".json")
	}
	for _, p := range pages {
		resp, err := c.Get("http://" + addr + p)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(p, "/backup/") {
			continue
		}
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

// Diff compares two sets of heartbeat pages and returns what differs. Clocks (the beat line) are ignored; the vitals must have the
// same keys and agree within a tolerance, since they are measured at different moments.
func Diff(old, nw map[string]string) []string {
	var out []string
	if strings.TrimSpace(old["/"]) != strings.TrimSpace(nw["/"]) {
		out = append(out, fmt.Sprintf("/: old %q, new %q", strings.TrimSpace(old["/"]), strings.TrimSpace(nw["/"])))
	}
	for _, p := range []string{"/problems", "/checks"} {
		a, b := lineSet(old[p]), lineSet(nw[p])
		if p == "/checks" {
			a, b = lineSet(timeless(old[p])), lineSet(timeless(nw[p])) // the response time differs between any two samples
		}
		for _, l := range sortedBool(a) {
			if !b[l] {
				out = append(out, fmt.Sprintf("%s: only in old: %s", p, l))
			}
		}
		for _, l := range sortedBool(b) {
			if !a[l] {
				out = append(out, fmt.Sprintf("%s: only in new: %s", p, l))
			}
		}
	}
	out = append(out, diffBackups(old, nw)...)
	ov, nv := vitalMap(old["/vitals"]), vitalMap(nw["/vitals"])
	for _, k := range sortedNums(ov) {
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
	for _, k := range sortedNums(nv) {
		if _, ok := ov[k]; !ok {
			out = append(out, fmt.Sprintf("/vitals: %s only in new", k))
		}
	}
	return out
}

// diffBackups compares the backup reports present on either side. The old heartbeat copies a report at most every 15 minutes, so the new
// side may be newer than the old; it must never be older, and the identity fields must agree.
func diffBackups(old, nw map[string]string) []string {
	keys := map[string]bool{}
	for k := range old {
		if strings.HasPrefix(k, "/backup/") {
			keys[k] = true
		}
	}
	for k := range nw {
		if strings.HasPrefix(k, "/backup/") {
			keys[k] = true
		}
	}
	var out []string
	for _, k := range sortedBool(keys) {
		o, hasOld := old[k]
		n, hasNew := nw[k]
		switch {
		case hasOld && !hasNew:
			out = append(out, k+": only in old")
		case !hasOld && hasNew:
			out = append(out, k+": only in new")
		default:
			var a, b struct {
				Service, Source, Destination string
				Epoch                        float64 `json:"last_backup_epoch"`
			}
			if json.Unmarshal([]byte(o), &a) != nil || json.Unmarshal([]byte(n), &b) != nil {
				out = append(out, k+": not valid JSON on one side")
				continue
			}
			if a.Service != b.Service || a.Source != b.Source || a.Destination != b.Destination {
				out = append(out, fmt.Sprintf("%s: identity differs: old %s/%s/%s, new %s/%s/%s", k, a.Service, a.Source, a.Destination, b.Service, b.Source, b.Destination))
			}
			if b.Epoch < a.Epoch {
				out = append(out, fmt.Sprintf("%s: new report is older than the old one (%v < %v)", k, b.Epoch, a.Epoch))
			}
		}
	}
	return out
}

var msRE = regexp.MustCompile(`\b\d+ms\b`)

// timeless replaces the "<n>ms" response times in /checks lines with "Nms".
func timeless(s string) string { return msRE.ReplaceAllString(s, "Nms") }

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

func sortedBool(m map[string]bool) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

func sortedNums(m map[string][]float64) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

// FetchFunc fetches the pages of a heartbeat; Shadow takes it as a parameter so tests need no network.
type FetchFunc func(addr string) (map[string]string, error)

// persistent is how many samples in a row must differ before a difference is reported: the old heartbeat refreshes its report once a
// minute and copies it every 30 seconds, so a single differing sample is usually just that lag.
const persistent = 3

// Shadow compares this host's heartbeat pages with the old heartbeat's every interval, until ctx ends, and logs only what matters: a
// difference that lasted at least three samples (and each change of it), the all-clear, and an hourly summary, which is the evidence a
// cutover is judged on.
func Shadow(ctx context.Context, fetch FetchFunc, oldAddr, newAddr string, interval time.Duration, logf func(format string, args ...any)) {
	if fetch == nil {
		fetch = func(addr string) (map[string]string, error) { return Fetch(addr) }
	}
	if logf == nil {
		logf = log.Printf
	}
	var streak, samples, bad int
	var reported string // the difference currently reported, "" if none
	hourStart := time.Now()
	sample := func() string {
		old, err := fetch(oldAddr)
		if err != nil {
			return "the old heartbeat is not answering: " + err.Error()
		}
		nw, err := fetch(newAddr)
		if err != nil {
			return "the new pages are not answering: " + err.Error()
		}
		return strings.Join(Diff(old, nw), "; ")
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		d := sample()
		samples++
		if d != "" {
			bad++
			streak++
		} else {
			streak = 0
		}
		switch {
		case streak >= persistent && d != reported:
			logf("shadow: differs from the old heartbeat for %d samples: %s", streak, d)
			reported = d
		case d == "" && reported != "":
			logf("shadow: matches the old heartbeat again")
			reported = ""
		}
		if time.Since(hourStart) >= time.Hour {
			logf("shadow: last hour: %d samples, %d with a difference (a single one is normally refresh lag)", samples, bad)
			samples, bad, hourStart = 0, 0, time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
