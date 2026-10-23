// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package edgedns

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeCloudflare answers the zone, record and load balancer lists of two zones.
func fakeCloudflare(t *testing.T) *httptest.Server {
	t.Helper()
	reply := func(w http.ResponseWriter, v any) {
		json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v})
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]string{{"message": "bad token"}}})
			return
		}
		switch r.URL.Path {
		case "/zones":
			reply(w, []map[string]string{{"id": "z1", "name": "example.dev"}, {"id": "z2", "name": "example.link"}})
		case "/zones/z1/dns_records":
			reply(w, []Record{
				{Type: "A", Name: "racknerd.example.dev", Content: "192.0.2.1"},
				{Type: "CNAME", Name: "git.example.dev", Content: "racknerd.example.dev"},
				{Type: "CNAME", Name: "pages.example.dev", Content: "racknerd.example.dev"},
				{Type: "CNAME", Name: "status.example.dev", Content: "edge2.example.dev"},
			})
		case "/zones/z1/load_balancers":
			reply(w, []map[string]string{{"id": "lb1", "name": "racknerd.example.dev"}, {"id": "lb2", "name": "edge2.example.dev"}})
		case "/zones/z2/dns_records":
			reply(w, []Record{{Type: "A", Name: "example.link", Content: "192.0.2.1"}})
		case "/zones/z2/load_balancers":
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]string{{"message": "no permission"}}})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestThePlanSaysWhatEachNameNeeds(t *testing.T) {
	srv := fakeCloudflare(t)
	defer srv.Close()
	zones, err := (&Client{Token: "tok", Base: srv.URL}).Zones(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(zones) != 2 || zones[0].LoadBalancers["racknerd.example.dev"] != "lb1" || len(zones[1].LoadBalancers) != 0 {
		t.Fatalf("zones, with the load balancers it can read: %+v", zones)
	}
	wants := []Want{
		{Name: "racknerd.example.dev", Type: "A", Content: []string{"192.0.2.1"}},
		{Name: "live.example.dev", Type: "A", Content: []string{"192.0.2.1", "192.0.2.2"}},
		{Name: "git.example.dev", Type: "CNAME", Content: []string{"racknerd.example.dev"}},
		{Name: "pages.example.dev", Type: "CNAME", Content: []string{"live.example.dev"}},
		{Name: "example.link", Type: "CNAME", Content: []string{"racknerd.example.dev"}},
		{Name: "other.example.org", Type: "CNAME", Content: []string{"live.example.dev"}},
	}
	got := map[string]Item{}
	for _, it := range Plan(zones, wants) {
		got[it.Name] = it
	}
	for name, want := range map[string]string{
		"racknerd.example.dev": Balanced, // a load balancer answers; the A under it is right
		"live.example.dev":     Create,
		"git.example.dev":      OK,
		"pages.example.dev":    Repoint, // to the live target
		"example.link":         Repoint, // an A record becomes a CNAME
		"other.example.org":    NoZone,
	} {
		if got[name].Action != want {
			t.Errorf("%s: %+v, want %s", name, got[name], want)
		}
	}
	if !strings.Contains(got["racknerd.example.dev"].Now, "A 192.0.2.1 under it") || !got["live.example.dev"].Target {
		t.Errorf("details: %+v %+v", got["racknerd.example.dev"], got["live.example.dev"])
	}
	if _, err := (&Client{Token: "nope", Base: srv.URL}).Zones(context.Background()); err == nil || !strings.Contains(err.Error(), "bad token") {
		t.Errorf("a refused token says why: %v", err)
	}
}

func TestZoneOfTakesTheLongestZone(t *testing.T) {
	zs := []Zone{{Name: "example.dev"}, {Name: "sub.example.dev"}}
	if z, _ := ZoneOf(zs, "a.sub.example.dev"); z.Name != "sub.example.dev" {
		t.Errorf("%s", z.Name)
	}
	if z, ok := ZoneOf(zs, "example.dev"); !ok || z.Name != "example.dev" {
		t.Errorf("an apex is in its own zone: %v %s", ok, z.Name)
	}
	if _, ok := ZoneOf(zs, "notexample.dev"); ok {
		t.Error("a suffix that is not at a dot is not the zone")
	}
}

func TestATargetsRecordIsReadAndPointed(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(v any) { json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
		switch {
		case r.URL.Path == "/zones":
			reply([]map[string]string{{"id": "z1", "name": "example.dev"}, {"id": "z9", "name": "sub.example.dev"}})
		case r.URL.Path == "/zones/z1/dns_records" && r.Method == http.MethodGet:
			if r.URL.Query().Get("type") != "A" || r.URL.Query().Get("name") != "live.example.dev" {
				t.Errorf("asked %s", r.URL.RawQuery)
			}
			reply([]Record{{ID: "r1", Type: "A", Name: "live.example.dev", Content: "192.0.2.1", TTL: 60}})
		case r.Method == http.MethodPatch || r.Method == http.MethodPost:
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			got = append(got, r.Method+" "+r.URL.Path+" "+b["content"].(string))
			reply(map[string]string{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{Token: "tok", Base: srv.URL}
	zone, rec, found, err := c.ARecord(context.Background(), "live.example.dev")
	if err != nil || !found || zone != "z1" || rec.ID != "r1" || rec.Content != "192.0.2.1" {
		t.Fatalf("%s %+v %v %v", zone, rec, found, err)
	}
	if err := c.PointA(context.Background(), zone, rec.ID, "live.example.dev", "192.0.2.2", 60); err != nil {
		t.Fatal(err)
	}
	if err := c.PointA(context.Background(), zone, "", "live.example.dev", "192.0.2.2", 60); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "; ") != "PATCH /zones/z1/dns_records/r1 192.0.2.2; POST /zones/z1/dns_records 192.0.2.2" {
		t.Fatalf("writes: %v", got)
	}
}

func TestResolveFollowsCNAMEsWildcardsAndLoadBalancers(t *testing.T) {
	zones := []Zone{{ID: "z1", Name: "example.dev", LoadBalancers: map[string]string{"racknerd.example.dev": "lb1"}, Records: []Record{
		{Type: "A", Name: "racknerd.example.dev", Content: "192.0.2.1"},
		{Type: "A", Name: "live.example.dev", Content: "192.0.2.1"},
		{Type: "CNAME", Name: "git.example.dev", Content: "racknerd.example.dev"},
		{Type: "CNAME", Name: "*.example.dev", Content: "racknerd.example.dev"},
		{Type: "CNAME", Name: "loop.example.dev", Content: "loop.example.dev"},
	}}}
	for name, want := range map[string]string{
		"git.example.dev":  "192.0.2.1 git.example.dev > racknerd.example.dev (load balancer)",
		"new.example.dev":  "192.0.2.1 new.example.dev (by *.example.dev) > *.example.dev > racknerd.example.dev (load balancer)",
		"live.example.dev": "192.0.2.1 live.example.dev",
		"x.other.dev":      " x.other.dev (outside the zones)",
	} {
		addr, via := Resolve(zones, name)
		if got := addr + " " + via; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if addr, via := Resolve(zones, "loop.example.dev"); addr != "" || !strings.HasSuffix(via, "(too many hops)") {
		t.Errorf("a loop: %q %q", addr, via)
	}
}

func TestStepsMakeTargetsFirstAndSayWhatMoves(t *testing.T) {
	zones := []Zone{{ID: "z1", Name: "example.dev", LoadBalancers: map[string]string{"edge2.example.dev": "lb2"}, Records: []Record{
		{ID: "r1", Type: "A", Name: "racknerd.example.dev", Content: "192.0.2.1", TTL: 300},
		{ID: "r2", Type: "A", Name: "edge2.example.dev", Content: "192.0.2.2"},
		{ID: "r3", Type: "CNAME", Name: "git.example.dev", Content: "racknerd.example.dev", TTL: 1},
		{ID: "r4", Type: "CNAME", Name: "ntfy.example.dev", Content: "racknerd.example.dev", TTL: 1},
		{ID: "r5", Type: "A", Name: "odd.example.dev", Content: "192.0.2.9"},
	}}}
	wants := []Want{
		{Name: "racknerd.example.dev", Type: "A", Content: []string{"192.0.2.1"}},
		{Name: "edge2.example.dev", Type: "A", Content: []string{"192.0.2.2"}},
		{Name: "live.example.dev", Type: "A", Content: []string{"192.0.2.1", "192.0.2.2"}},
		{Name: "live2.example.dev", Type: "A", Content: []string{"192.0.2.2", "192.0.2.1"}},
		{Name: "git.example.dev", Type: "CNAME", Content: []string{"live.example.dev"}},
		{Name: "ntfy.example.dev", Type: "CNAME", Content: []string{"live2.example.dev"}},
		{Name: "new.example.dev", Type: "CNAME", Content: []string{"live.example.dev"}},
		{Name: "odd.example.dev", Type: "CNAME", Content: []string{"live.example.dev"}},
	}
	steps := Steps(zones, Plan(zones, wants), wants, 60)
	var got []string
	for _, s := range steps {
		line := s.Name + " " + s.Do + " " + s.After.Content
		if s.Moves() {
			line += " MOVES " + s.From + ">" + s.To
		}
		got = append(got, line)
	}
	// racknerd is already right: no step at all
	exp := strings.Join([]string{
		"edge2.example.dev skip 192.0.2.2",
		"live.example.dev create 192.0.2.1",
		"live2.example.dev create 192.0.2.2",
		"git.example.dev repoint live.example.dev",
		"ntfy.example.dev repoint live2.example.dev MOVES 192.0.2.1>192.0.2.2",
		"new.example.dev create live.example.dev",
		"odd.example.dev skip live.example.dev",
	}, "\n")
	if strings.Join(got, "\n") != exp {
		t.Fatalf("steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), exp)
	}
	if s := steps[1]; s.After.TTL != 60 || s.After.Type != "A" {
		t.Errorf("a target is made with the targets' TTL: %+v", s.After)
	}
	if s := steps[3]; s.Before == nil || s.Before.Content != "racknerd.example.dev" || s.After.ID != "r3" || s.After.TTL != 1 {
		t.Errorf("a repoint keeps the record and its TTL, and what it was: %+v %+v", s.Before, s.After)
	}
	if s := steps[6]; !strings.Contains(s.Why, "A 192.0.2.9") {
		t.Errorf("a name of another type is left to a person: %q", s.Why)
	}
}
