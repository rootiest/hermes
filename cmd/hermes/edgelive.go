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
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/edgedns"
	"git.rootiest.dev/rootiest/hermes/internal/edgelive"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// edgeLiveEvery is how often a live target's decider looks.
const edgeLiveEvery = 30 * time.Second

// edgeLiveKey is a live target's name among the failover events and states.
func edgeLiveKey(target string) string { return "dns:" + target }

// liveTargets are the live targets this host decides (docs/flip.md, step 2), but those whose mode is off.
func liveTargets(m *manifest.Manifest, self string) []manifest.DNSTarget {
	var out []manifest.DNSTarget
	if m.DNS == nil {
		return nil
	}
	for _, t := range m.DNS.Targets {
		if len(t.Hosts) > 0 && t.Decider == self && t.LiveMode() != manifest.ModeOff {
			out = append(out, t)
		}
	}
	return out
}

// edgeView is what one look saw of one host of a live target: whether it serves, and each view (this host's first, then the witnesses' it asked).
type edgeView struct {
	Serves bool
	Views  []string
}

// edgeLook sees whether each host of a live target serves its check: from here first, and when it does not, from the witnesses (every other host
// that is not one of the target's), any one of which seeing it serve is enough. A decider cut off from the internet so sees nothing move.
func edgeLook(m *manifest.Manifest, t manifest.DNSTarget, self string) func(ctx context.Context) map[string]edgeView {
	var witnesses []string
	for h := range m.Hosts {
		if h != self && !slices.Contains(t.Hosts, h) && m.Hosts[h].ServesAPI() {
			witnesses = append(witnesses, h)
		}
	}
	sort.Strings(witnesses)
	client := &http.Client{Timeout: edgedns.FetchTimeout + 5*time.Second}
	ask := func(ctx context.Context, w, host string) (bool, string, error) {
		u := peerBase(m.Hosts[w]) + "/v1/edge?target=" + url.QueryEscape(t.Name) + "&host=" + url.QueryEscape(host)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return false, "", err
		}
		resp, err := client.Do(req)
		if err != nil {
			return false, "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false, "", fmt.Errorf("answered %s", resp.Status)
		}
		var v struct {
			Host, Target, Edge string
			Serves             bool
			Status             string
		}
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
			return false, "", err
		}
		if v.Host != w || v.Target != t.Name || v.Edge != host {
			return false, "", fmt.Errorf("answered for %s about %s at %s", v.Host, v.Target, v.Edge)
		}
		return v.Serves, v.Status, nil
	}
	one := func(ctx context.Context, host string) edgeView {
		ok, status := edgedns.Serves(ctx, t.Check, m.Hosts[host].Public)
		v := edgeView{Serves: ok, Views: []string{self + ": " + status}}
		if ok || len(witnesses) == 0 {
			return v
		}
		views := make([]string, len(witnesses))
		serves := make([]bool, len(witnesses))
		var wg sync.WaitGroup
		for i, w := range witnesses {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, status, err := ask(ctx, w, host)
				switch {
				case err != nil:
					views[i] = w + ": no opinion (" + err.Error() + ")"
				case ok:
					views[i], serves[i] = w+": "+status+" (serves)", true
				default:
					views[i] = w + ": " + status
				}
			}()
		}
		wg.Wait()
		v.Serves = slices.Contains(serves, true)
		v.Views = append(v.Views, views...)
		return v
	}
	return func(ctx context.Context) map[string]edgeView {
		out := make(map[string]edgeView, len(t.Hosts))
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, h := range t.Hosts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v := one(ctx, h)
				mu.Lock()
				out[h] = v
				mu.Unlock()
			}()
		}
		wg.Wait()
		return out
	}
}

// edgeTokenFile reads the host's DNS token afresh each time (a new one is used without a restart).
func edgeTokenFile(m *manifest.Manifest, home string) func() (string, error) {
	p := m.DNS.DNSTokenPath()
	if !filepath.IsAbs(p) {
		p = filepath.Join(home, p)
	}
	return func() (string, error) {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
}

// edgePoint is where a target's record points now: the host whose public address it holds ("" for none of them), and the record.
func edgePoint(ctx context.Context, m *manifest.Manifest, t manifest.DNSTarget, c *edgedns.Client) (host, zone string, rec edgedns.Record, found bool, err error) {
	zone, rec, found, err = c.ARecord(ctx, t.Name)
	if err != nil {
		return "", "", rec, false, err
	}
	for _, h := range t.Hosts {
		if found && rec.Content == m.Hosts[h].Public {
			host = h
		}
	}
	return host, zone, rec, found, nil
}

// edgeLiveDecider moves one live target.
type edgeLiveDecider struct {
	m      *manifest.Manifest
	t      manifest.DNSTarget
	mode   string
	look   func(ctx context.Context) map[string]edgeView
	token  func() (string, error)
	base   string // Cloudflare's API ("": the real one)
	db     *state.DB
	health *daemonHealth
	send   func(title, body string)
	logf   func(string, ...any)
	now    func() time.Time
	last   string // what the last look said, so that it is said once
}

type edgeConfigError struct{ err error }

func (e edgeConfigError) Error() string { return e.err.Error() }
func (e edgeConfigError) Unwrap() error { return e.err }

func (d *edgeLiveDecider) record(ctx context.Context, kind, detail string) {
	if d.db == nil {
		return
	}
	if err := d.db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: edgeLiveKey(d.t.Name), At: d.now().UTC(), Kind: kind, Detail: detail}); err != nil {
		d.logf("dns live: %s: recording an event: %v", d.t.Name, err)
	}
}

func viewsLine(views map[string]edgeView, hosts []string) string {
	var parts []string
	for _, h := range hosts {
		v := views[h]
		word := "down"
		if v.Serves {
			word = "serves"
		}
		parts = append(parts, fmt.Sprintf("%s %s [%s]", h, word, strings.Join(v.Views, "; ")))
	}
	return strings.Join(parts, ", ")
}

// check is one look: what the edges serve, where the record points, the decision, and (in mode on) the move.
func (d *edgeLiveDecider) check(ctx context.Context) error {
	tok, err := d.token()
	if err != nil {
		return edgeConfigError{fmt.Errorf("the DNS token: %w", err)}
	}
	if tok == "" {
		return edgeConfigError{errors.New("the DNS token is empty")}
	}
	c := &edgedns.Client{Token: tok, Base: d.base}
	at, zone, rec, found, err := edgePoint(ctx, d.m, d.t, c)
	if err != nil {
		return err
	}
	views := d.look(ctx)
	up := map[string]bool{}
	for h, v := range views {
		up[h] = v.Serves
	}
	var st edgelive.State
	if d.db != nil {
		if raw, _, err := d.db.LoadShadow(ctx, edgeLiveKey(d.t.Name)); err != nil {
			return err
		} else if raw != nil {
			if err := json.Unmarshal(raw, &st); err != nil {
				d.logf("dns live: %s: the saved state is unreadable (%v); starting afresh", d.t.Name, err)
				st = edgelive.State{}
			}
		}
	}
	st, to, why := edgelive.Decide(st, edgelive.Facts{Now: d.now(), Up: up, At: at}, d.t.Hosts)
	if d.db != nil {
		raw, _ := json.Marshal(st)
		if err := d.db.SaveShadow(ctx, edgeLiveKey(d.t.Name), raw, d.now()); err != nil {
			return err
		}
	}
	// said once per change of where it points, what each host does and the decision (the reasons' durations grow every look)
	said := "at " + at + ", to " + to
	for _, h := range d.t.Hosts {
		said += fmt.Sprintf(", %s %v", h, up[h])
	}
	if said != d.last {
		d.last = said
		line := viewsLine(views, d.t.Hosts)
		if to == "" {
			d.logf("dns live: %s: %s (%s)", d.t.Name, why, line)
			d.record(ctx, "checks", why+" ("+line+")")
		} else if d.mode != manifest.ModeOn {
			d.logf("dns live: %s: would point at %s (dry run): %s (%s)", d.t.Name, to, why, line)
			d.record(ctx, "dns-live", "would point at "+to+" (dry run): "+why+" ("+line+")")
		}
	}
	if to == "" || d.mode != manifest.ModeOn {
		return nil
	}
	id := ""
	if found {
		id = rec.ID
	}
	if err := c.PointA(ctx, zone, id, d.t.Name, d.m.Hosts[to].Public, d.m.DNS.TargetTTL()); err != nil {
		return fmt.Errorf("pointing at %s: %w", to, err)
	}
	d.last = ""
	d.logf("dns live: %s: points at %s (%s) now: %s", d.t.Name, to, d.m.Hosts[to].Public, why)
	d.record(ctx, "dns-live", "pointed at "+to+": "+why)
	if d.send != nil {
		d.send(d.t.Name+" now points at "+to, why+".\n\n"+viewsLine(views, d.t.Hosts))
	}
	return nil
}

// Run looks every edgeLiveEvery until ctx ends, and prunes the old events once a day.
func (d *edgeLiveDecider) Run(ctx context.Context) {
	failing := ""
	var pruned time.Time
	for {
		err := d.check(ctx)
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			d.logf("dns live: %s: %v", d.t.Name, err)
		case err == nil:
			failing = ""
		}
		delay := networkProblemDelay
		var cfgErr edgeConfigError
		if err == nil || errors.As(err, &cfgErr) {
			delay = 0
		}
		d.health.Set(edgeLiveKey(d.t.Name), "dns "+d.t.Name, "cannot be judged", err, delay)
		if d.db != nil && d.now().Sub(pruned) > 24*time.Hour {
			pruned = d.now()
			if _, err := d.db.PruneFailoverEvents(ctx, d.now().Add(-failover.EventRetention)); err != nil {
				d.logf("dns live: pruning old events: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(edgeLiveEvery):
		}
	}
}

// startEdgeLive runs the decider of each live target this host decides (docs/flip.md, step 2); its mode is dry-run unless the manifest says on.
func startEdgeLive(ctx context.Context, m *manifest.Manifest, self, home string, e *notify.Engine, health *daemonHealth) func() {
	targets := liveTargets(m, self)
	if len(targets) == 0 {
		return func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("dns live: %v; no live target is decided here", err)
		for _, t := range targets {
			health.Set(edgeLiveKey(t.Name), "dns "+t.Name, "not deciding", err, 0)
		}
		return func() {}
	}
	var send func(title, body string)
	if e != nil {
		send = func(title, body string) {
			if _, err := e.Send(context.Background(), notify.Message{Source: self + "/dns-live", Severity: string(manifest.SeverityWarn), Title: title, Body: body}); err != nil {
				log.Printf("dns live: notifying: %v", err)
			}
		}
	}
	for _, t := range targets {
		d := &edgeLiveDecider{m: m, t: t, mode: t.LiveMode(), look: edgeLook(m, t, self), token: edgeTokenFile(m, home), db: db, health: health, send: send,
			logf: log.Printf, now: time.Now}
		log.Printf("dns live: %s: %s; looking every %s at %v (leaves a host down %s, comes back after %s up)", t.Name, d.mode, edgeLiveEvery, t.Hosts,
			edgelive.FailAfter, edgelive.HealAfter)
		go d.Run(ctx)
	}
	return func() { db.Close() }
}

const dnsLiveUsage = "usage: hermes dns live [--manifest FILE] [--state FILE] [target ...]   (on the targets' decider; read-only)"

// dnsLive is `hermes dns live`: what each live target's decider sees now and would decide, from the state it keeps. Read-only.
func dnsLive(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dns live", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	statePath := fs.String("state", defaultStatePath(), "state database (the decider's remembered state)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(stderr, dnsLiveUsage)
		return 2
	}
	path := *mp
	if path == "" {
		path = defaultManifestPath()
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if m.DNS == nil {
		fmt.Fprintln(stderr, "hermes: the manifest has no dns section")
		return 1
	}
	var targets []manifest.DNSTarget
	for _, t := range m.DNS.Targets {
		if len(t.Hosts) > 0 && (fs.NArg() == 0 || slices.Contains(fs.Args(), t.Name)) {
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		fmt.Fprintln(stderr, "hermes: no such live target")
		return 1
	}
	home, _ := os.UserHomeDir()
	tok, err := dnsToken(m, home)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	var db *state.DB
	if _, err := os.Stat(*statePath); err == nil {
		db, _ = state.Open(*statePath)
	}
	if db != nil {
		defer db.Close()
	}
	here := catalog.Self(m) // the views are this host's and the others', wherever it runs
	if here == "" {
		here = "here"
	}
	ctx := context.Background()
	code := 0
	for _, t := range targets {
		at, _, rec, found, err := edgePoint(ctx, m, t, &edgedns.Client{Token: tok})
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %s: %v\n", t.Name, err)
			code = 1
			continue
		}
		views := edgeLook(m, t, here)(ctx)
		up := map[string]bool{}
		for h, v := range views {
			up[h] = v.Serves
		}
		var st edgelive.State
		if db != nil {
			if raw, _, err := db.LoadShadow(ctx, edgeLiveKey(t.Name)); err == nil && raw != nil {
				_ = json.Unmarshal(raw, &st)
			}
		}
		_, to, why := edgelive.Decide(st, edgelive.Facts{Now: time.Now(), Up: up, At: at}, t.Hosts)
		now := "no A record"
		if found {
			now = rec.Content
			if at != "" {
				now += " (" + at + ")"
			}
		}
		fmt.Fprintf(stdout, "%s  mode %s, decided by %s, checks %s\n  points at: %s\n", t.Name, t.LiveMode(), t.Decider, t.Check, now)
		for _, h := range t.Hosts {
			v := views[h]
			word := "DOWN"
			if v.Serves {
				word = "serves"
			}
			fmt.Fprintf(stdout, "  %-10s %-6s  %s\n", h, word, strings.Join(v.Views, "; "))
		}
		decision := "stay: " + why
		if to != "" {
			decision = "point at " + to + ": " + why
		}
		fmt.Fprintf(stdout, "  decision: %s\n\n", decision)
	}
	return code
}
