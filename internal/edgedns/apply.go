// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package edgedns

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// This file is the write side of the plan (docs/flip.md, step 3): creating the targets and the names, and repointing a name's CNAME. It never
// changes a record's type and never touches a name a load balancer answers for; those wait for the load balancers to go (step 5).

// CreateRecord makes a record (not proxied unless rec says so) and returns its id.
func (c *Client) CreateRecord(ctx context.Context, zoneID string, rec Record) (string, error) {
	body, _ := json.Marshal(map[string]any{"type": rec.Type, "name": rec.Name, "content": rec.Content, "ttl": orAuto(rec.TTL), "proxied": rec.Proxied})
	var out Record
	if err := c.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(zoneID)+"/dns_records", bytes.NewReader(body), &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// UpdateRecord sets a record's content, TTL and proxying (its type and name stay).
func (c *Client) UpdateRecord(ctx context.Context, zoneID string, rec Record) error {
	body, _ := json.Marshal(map[string]any{"content": rec.Content, "ttl": orAuto(rec.TTL), "proxied": rec.Proxied})
	return c.do(ctx, http.MethodPatch, "/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(rec.ID), bytes.NewReader(body), nil)
}

// DeleteRecord removes a record.
func (c *Client) DeleteRecord(ctx context.Context, zoneID, id string) error {
	return c.do(ctx, http.MethodDelete, "/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(id), nil, nil)
}

func orAuto(ttl int) int {
	if ttl <= 0 {
		return 1 // Cloudflare's automatic TTL
	}
	return ttl
}

// Resolve is the address a name is answered with, from the zones alone: its CNAMEs followed to an A record (or, for a name with no record, the
// wildcard of its parent). A load balancer is followed to the A record under it, and says so. "" is a name that ends nowhere.
func Resolve(zones []Zone, name string) (addr, via string) {
	first := func(z Zone, name string) (Record, bool) {
		for _, r := range z.Records {
			if r.Name == name && (r.Type == "A" || r.Type == "CNAME") {
				return r, true
			}
		}
		return Record{}, false
	}
	var path []string
	for hop := 0; hop < 8; hop++ {
		z, ok := ZoneOf(zones, name)
		if !ok {
			return "", strings.Join(append(path, name+" (outside the zones)"), " > ")
		}
		rec, found := first(z, name)
		if i := strings.Index(name, "."); !found && i > 0 && !strings.HasPrefix(name, "*.") {
			wild := "*." + name[i+1:]
			if rec, found = first(z, wild); found {
				path = append(path, name+" (by "+wild+")")
				name = wild
			}
		}
		label := name
		if _, lb := z.LoadBalancers[name]; lb {
			label += " (load balancer)"
		}
		path = append(path, label)
		switch {
		case !found:
			return "", strings.Join(path, " > ")
		case rec.Type == "A":
			return rec.Content, strings.Join(path, " > ")
		}
		name = strings.TrimSuffix(rec.Content, ".")
	}
	return "", strings.Join(path, " > ") + " (too many hops)"
}

// Step is one change of an apply: what it does and to which record.
type Step struct {
	Name   string  `json:"name"`
	Do     string  `json:"do"` // "create" or "repoint"; "skip" (with Why) when an apply leaves it
	Why    string  `json:"why,omitempty"`
	Zone   string  `json:"zone,omitempty"`
	Before *Record `json:"before,omitempty"` // the record a repoint changes, as it was
	After  Record  `json:"after"`            // the record as it is made or becomes
	From   string  `json:"from,omitempty"`   // the address the name is answered with now ("" for none)
	To     string  `json:"to,omitempty"`     // and after the change
}

// Moves says whether the step changes the address a name is answered with.
func (s Step) Moves() bool { return s.Do != "skip" && s.From != "" && s.From != s.To }

// Steps are the changes that carry out a plan: targets first, so that a name is never pointed at a target that does not exist yet. ttl is the
// targets' TTL. A live target that does not exist is made at its first host (its decider then moves it as it sees fit).
func Steps(zones []Zone, plan []Item, wants []Want, ttl int) []Step {
	want := map[string]Want{}
	for _, w := range wants {
		want[w.Name] = w
	}
	after := map[string]string{} // a target's address once the steps are done
	for _, it := range plan {
		if it.Target {
			if addr, _ := Resolve(zones, it.Name); addr != "" {
				after[it.Name] = addr
			}
			if it.Action == Create || it.Action == Repoint {
				after[it.Name] = want[it.Name].Content[0]
			}
		}
	}
	var out []Step
	for _, targets := range []bool{true, false} {
		for _, it := range plan {
			if it.Target != targets || it.Action == OK {
				continue
			}
			w := want[it.Name]
			st := Step{Name: it.Name, Zone: it.Zone, After: Record{Type: w.Type, Name: it.Name, Content: w.Content[0]}}
			if it.Target {
				st.After.TTL = ttl
			}
			st.From, _ = Resolve(zones, it.Name)
			st.To = st.After.Content
			if !it.Target {
				st.To = after[st.After.Content]
			}
			switch {
			case it.Action == Balanced:
				st.Do, st.Why = "skip", "a load balancer answers for it (step 5: the record under it takes over when the load balancer goes)"
			case it.Action == NoZone:
				st.Do, st.Why = "skip", "the token sees no zone for it"
			case it.Action == Create:
				st.Do = "create"
			case len(it.Have) == 1 && it.Have[0].Type == w.Type:
				before := it.Have[0]
				st.Do, st.Before = "repoint", &before
				st.After.ID, st.After.TTL = before.ID, before.TTL
				if it.Target {
					st.After.TTL = ttl
				}
			default:
				st.Do, st.Why = "skip", fmt.Sprintf("it has %s now: an apply only changes one record of the same type (change it by hand)", it.Now)
			}
			out = append(out, st)
		}
	}
	return out
}
