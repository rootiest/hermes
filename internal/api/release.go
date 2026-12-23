// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"log"
	"net"
	"net/http"
	"net/netip"
)

// ReleaseRoutes adds endpoints of internal/release to the API, each behind allow.
type ReleaseRoutes interface {
	Routes(mux *http.ServeMux, allow func(http.HandlerFunc) http.HandlerFunc)
}

// fromWorkstation admits only the devices the manifest names in release.from, by their exact tailnet address, on top of the usual check of who is
// calling. It is the outer door only: what they send is checked by its signatures.
func (s *Server) fromWorkstation(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.Auth.Identify(r)
		if !ok || id.Kind != "device" || !s.isWorkstation(r.RemoteAddr) {
			log.Printf("api: refused %s from %s", r.URL.Path, r.RemoteAddr)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed: a release is taken only from the devices the manifest names in release.from"})
			return
		}
		h(w, r)
	}
}

func (s *Server) isWorkstation(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil || s.Manifest.Release == nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	for _, name := range s.Manifest.Release.From {
		if d, err := netip.ParseAddr(s.Manifest.Devices[name].Tailnet); err == nil && d.Unmap() == ip.Unmap() {
			return true
		}
	}
	return false
}
