// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package edgedns points the public names at the hosts through plain Cloudflare DNS records, in place of Cloudflare's load balancers
// (docs/flip.md). Every public name is a CNAME to a target, and only the targets' A records ever change. This file is the read side: what the
// zones hold, and the plan that compares it with what the manifest says.
package edgedns

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Record is one DNS record as Cloudflare holds it.
type Record struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
}

// Zone is one Cloudflare zone, with its records and the names its load balancers answer for.
type Zone struct {
	ID, Name      string
	Records       []Record
	LoadBalancers map[string]string // name -> load balancer id
}

// Client reads (and, in the flip, writes) Cloudflare's DNS with an API token.
type Client struct {
	Token string
	Base  string // default https://api.cloudflare.com/client/v4
	HTTP  *http.Client
}

func (c *Client) base() string {
	if c.Base != "" {
		return c.Base
	}
	return "https://api.cloudflare.com/client/v4"
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env struct {
		Success bool                       `json:"success"`
		Errors  []struct{ Message string } `json:"errors"`
		Result  json.RawMessage            `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&env); err != nil {
		return fmt.Errorf("cloudflare %s %s: %s: %w", method, path, resp.Status, err)
	}
	if !env.Success {
		var msgs []string
		for _, e := range env.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("cloudflare %s %s: %s: %s", method, path, resp.Status, strings.Join(msgs, "; "))
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

// Zones are the zones the token can see, each with its records and load balancers. A zone whose load balancers cannot be read (a token without
// that permission) has none listed.
func (c *Client) Zones(ctx context.Context) ([]Zone, error) {
	var zs []struct{ ID, Name string }
	if err := c.do(ctx, http.MethodGet, "/zones?per_page=50", nil, &zs); err != nil {
		return nil, err
	}
	var out []Zone
	for _, z := range zs {
		zone := Zone{ID: z.ID, Name: z.Name, LoadBalancers: map[string]string{}}
		if err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(z.ID)+"/dns_records?per_page=5000", nil, &zone.Records); err != nil {
			return nil, err
		}
		var lbs []struct{ ID, Name string }
		if c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(z.ID)+"/load_balancers", nil, &lbs) == nil {
			for _, lb := range lbs {
				zone.LoadBalancers[lb.Name] = lb.ID
			}
		}
		out = append(out, zone)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ZoneOf is the zone a name belongs to: the longest zone name it ends in.
func ZoneOf(zones []Zone, name string) (Zone, bool) {
	best, ok := Zone{}, false
	for _, z := range zones {
		if (name == z.Name || strings.HasSuffix(name, "."+z.Name)) && len(z.Name) > len(best.Name) {
			best, ok = z, true
		}
	}
	return best, ok
}

// Actions of the plan.
const (
	OK       = "ok"       // the zone already says what the manifest wants
	Create   = "create"   // no record answers for the name: one is made
	Repoint  = "repoint"  // a record answers with something else: it is changed
	Balanced = "balanced" // a load balancer answers for the name: the record under it is what remains when the load balancer goes
	NoZone   = "no-zone"  // the token sees no zone for the name
)

// Item is one name of the plan.
type Item struct {
	Name   string `json:"name"`
	Target bool   `json:"target,omitempty"` // a target (an A record) rather than a name (a CNAME to a target)
	Want   string `json:"want"`             // "CNAME live.rootiest.dev", "A 192.0.2.1", or the choice of a live target
	Now    string `json:"now"`
	Action string `json:"action"`
	// Zone and Have are the name's zone and the A, AAAA and CNAME records it has now (for an apply).
	Zone string   `json:"-"`
	Have []Record `json:"-"`
}

// Want is what the manifest wants for one name.
type Want struct {
	Name, Type string
	Content    []string // for a live target, the addresses it may hold; else one
}

// Plan compares the zones with what is wanted, name by name, in order.
func Plan(zones []Zone, wants []Want) []Item {
	var out []Item
	for _, w := range wants {
		it := Item{Name: w.Name, Target: w.Type == "A", Want: w.Type + " " + strings.Join(w.Content, " or ")}
		z, ok := ZoneOf(zones, w.Name)
		if !ok {
			it.Action, it.Now = NoZone, "-"
			out = append(out, it)
			continue
		}
		var have []Record
		for _, r := range z.Records {
			if r.Name == w.Name && (r.Type == "A" || r.Type == "AAAA" || r.Type == "CNAME") {
				have = append(have, r)
			}
		}
		var now []string
		match := false
		for _, r := range have {
			now = append(now, r.Type+" "+r.Content)
			for _, c := range w.Content {
				if r.Type == w.Type && strings.EqualFold(strings.TrimSuffix(r.Content, "."), c) && !r.Proxied {
					match = true
				}
			}
		}
		it.Now, it.Zone, it.Have = strings.Join(now, ", "), z.ID, have
		_, lb := z.LoadBalancers[w.Name]
		switch {
		case len(have) == 0 && !lb:
			it.Action, it.Now = Create, "-"
		case match && len(have) == 1 && !lb:
			it.Action = OK
		case lb:
			it.Action = Balanced
			it.Now = "load balancer (" + orDash(it.Now) + " under it)"
		default:
			it.Action = Repoint
		}
		out = append(out, it)
	}
	return out
}

func orDash(s string) string {
	if s == "" {
		return "nothing"
	}
	return s
}

// Wants are what the manifest wants: each target an A record (a group's at its owner's public address, a live one at one of its hosts'), then
// each name a CNAME to its target, in order. owner is a group's owner now (its home when nothing says otherwise).
func Wants(m *manifest.Manifest, owner func(group string) string) ([]Want, error) {
	if m.DNS == nil {
		return nil, nil
	}
	var out []Want
	for _, t := range m.DNS.Targets {
		w := Want{Name: t.Name, Type: "A"}
		if t.Group != "" {
			w.Content = []string{m.Hosts[owner(t.Group)].Public}
		} else {
			for _, h := range t.Hosts {
				w.Content = append(w.Content, m.Hosts[h].Public)
			}
		}
		out = append(out, w)
	}
	names, err := m.DNSNames()
	if err != nil {
		return nil, err
	}
	for _, n := range manifest.SortedDNSNames(names) {
		out = append(out, Want{Name: n, Type: "CNAME", Content: []string{names[n]}})
	}
	return out, nil
}
