// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

type oneRoute struct{}

func (oneRoute) Routes(mux *http.ServeMux, allow func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("POST /v1/release/stage", allow(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
}

func TestAReleaseIsTakenOnlyFromTheNamedDevices(t *testing.T) {
	m := &manifest.Manifest{
		Hosts:   map[string]manifest.Host{"a": {Tailnet: "100.64.0.1"}, "b": {Tailnet: "100.64.0.2"}},
		Devices: map[string]manifest.Device{"desk": {Tailnet: "100.64.0.9"}, "phone": {Tailnet: "100.64.0.8"}},
		Release: &manifest.Release{Site: "hermes.example.org", Hosts: []string{"a"}, From: []string{"desk"}},
	}
	ask := func(m *manifest.Manifest, auth Authorizer, from string) int {
		h := (&Server{Self: "a", Manifest: m, Auth: auth, Release: []ReleaseRoutes{oneRoute{}}}).Handler()
		r := httptest.NewRequest(http.MethodPost, "/v1/release/stage", nil)
		r.RemoteAddr = from
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for from, want := range map[string]int{
		"100.64.0.9:1000": http.StatusNoContent,
		"100.64.0.8:1000": http.StatusForbidden, // a device, but not a named one
		"100.64.0.2:1000": http.StatusForbidden, // a host
		"100.64.0.7:1000": http.StatusForbidden, // nobody
		"junk":            http.StatusForbidden,
	} {
		if got := ask(m, NewAllowlist(m), from); got != want {
			t.Errorf("%s: %d, want %d", from, got, want)
		}
	}
	// the address alone is not enough: whoever has it must also be known as a device
	if got := ask(m, hostAuth{}, "100.64.0.9:1000"); got != http.StatusForbidden {
		t.Errorf("identified as a host: %d", got)
	}
	none := *m
	none.Release = nil
	if got := ask(&none, NewAllowlist(m), "100.64.0.9:1000"); got != http.StatusForbidden {
		t.Errorf("no release section: %d", got)
	}
}

type hostAuth struct{}

func (hostAuth) Identify(*http.Request) (Identity, bool) {
	return Identity{Name: "b", Kind: "host"}, true
}
