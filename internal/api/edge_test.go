// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestEdgeIsAWitnessViewOfTheManifestsOwnURL(t *testing.T) {
	s := newServer(t, asHost{}, true)
	if rec := get(t, s, "/v1/edge?target=live.example.dev&host=beta"); rec.Code != http.StatusBadRequest {
		t.Errorf("no dns section: %d", rec.Code)
	}
	b := s.Manifest.Hosts["beta"]
	b.Public = "192.0.2.2"
	s.Manifest.Hosts["beta"] = b
	s.Manifest.DNS = &manifest.DNS{Targets: []manifest.DNSTarget{
		{Name: "racknerd.example.dev", Group: "a"},
		{Name: "live.example.dev", Hosts: []string{"beta"}, Decider: "alpha", Check: "https://pages.example.dev/"},
	}}
	var fetched []string
	s.EdgeCheck = func(_ context.Context, check, public string) (bool, string) {
		fetched = append(fetched, check+"@"+public)
		return true, "200 OK"
	}
	rec := get(t, s, "/v1/edge?target=live.example.dev&host=beta&check=https://evil.example/")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"serves": true`) || strings.Join(fetched, " ") != "https://pages.example.dev/@192.0.2.2" {
		t.Fatalf("%d %s %v", rec.Code, rec.Body.String(), fetched)
	}
	if get(t, s, "/v1/edge?target=live.example.dev&host=beta"); len(fetched) != 1 {
		t.Errorf("a result is reused for a while: %v", fetched)
	}
	for _, q := range []string{"target=live.example.dev&host=alpha", "target=racknerd.example.dev&host=beta", "target=nope.example.dev&host=beta", ""} {
		if rec := get(t, s, "/v1/edge?"+q); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, rec.Code)
		}
	}
	d := newServer(t, allowAll{}, true)
	d.Manifest.DNS = s.Manifest.DNS
	if rec := get(t, d, "/v1/edge?target=live.example.dev&host=beta"); rec.Code != http.StatusForbidden {
		t.Errorf("a device: %d, want 403", rec.Code)
	}
}

func TestEdgeOfAGroupIsTheHomeAtItsPublicAddress(t *testing.T) {
	s := newServer(t, asHost{}, true)
	b := s.Manifest.Hosts["beta"]
	b.Public = "192.0.2.2"
	s.Manifest.Hosts["beta"] = b
	s.Manifest.FailoverGroups = map[string]manifest.FailoverGroup{"a": {Home: "beta", Backups: []string{"alpha"}, Check: &manifest.GroupCheck{URL: "https://git.example.dev/"}}}
	var fetched []string
	s.GroupCheck = func(_ context.Context, u, public string) (bool, string) {
		fetched = append(fetched, u+"@"+public)
		return true, "502 Bad Gateway"
	}
	rec := get(t, s, "/v1/edge?group=a")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"group": "a"`) || !strings.Contains(rec.Body.String(), `"edge": "beta"`) ||
		!strings.Contains(rec.Body.String(), `"serves": true`) || strings.Join(fetched, " ") != "https://git.example.dev/@192.0.2.2" {
		t.Fatalf("%d %s %v", rec.Code, rec.Body.String(), fetched)
	}
	if rec := get(t, s, "/v1/edge?group=z"); rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown group: %d", rec.Code)
	}
	s.GroupCheck = nil
	if rec := get(t, s, "/v1/edge?group=a"); rec.Code != http.StatusNotImplemented {
		t.Errorf("no GroupCheck: %d", rec.Code)
	}
}
