// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"net"
	"net/http"
	"net/netip"
)

// Tailscale's address ranges: the CGNAT block it hands IPv4 addresses from, and its IPv6 ULA prefix.
var tailnetPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
}

// FromTailnet says whether a caller's address is a tailnet or loopback one.
func FromTailnet(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	if ip.IsLoopback() {
		return true
	}
	for _, p := range tailnetPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// TailnetOnly answers only tailnet and loopback callers, and 403 to the rest. It is for pages served on every address (a Home Assistant OS host,
// whose tailnet address refuses every client when bound alone): bound to the tailnet address, the pages need no such filter.
func TailnetOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !FromTailnet(r.RemoteAddr) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}
