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
