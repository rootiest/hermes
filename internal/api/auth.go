// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package api serves the catalog on the tailnet: this host's view, and the whole fleet.
package api

import (
	"net"
	"net/http"
	"net/netip"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Identity is who is calling.
type Identity struct {
	Name string // manifest host or device name
	Kind string // "host" or "device"
}

// Authorizer identifies the caller of a request. ok=false means unknown: the request is refused.
type Authorizer interface {
	Identify(r *http.Request) (Identity, bool)
}

// Allowlist identifies callers by their tailnet address and admits only the hosts and devices in the manifest. The listener binds only
// the host's tailnet address, so a connection can only arrive over the tailnet, where the source address is authenticated by the node key.
// Tailscale ACL tags (decided for later, required before any action endpoint) will add a second layer through tailscaled's whois.
type Allowlist struct {
	byAddr map[netip.Addr]Identity
}

// NewAllowlist builds the list from the manifest.
func NewAllowlist(m *manifest.Manifest) *Allowlist {
	a := &Allowlist{byAddr: map[netip.Addr]Identity{}}
	add := func(addr, name, kind string) {
		if ip, err := netip.ParseAddr(addr); err == nil {
			a.byAddr[ip.Unmap()] = Identity{Name: name, Kind: kind}
		}
	}
	for n, h := range m.Hosts {
		add(h.Tailnet, n, "host")
	}
	for n, d := range m.Devices {
		add(d.Tailnet, n, "device")
	}
	return a
}

// Identify implements Authorizer.
func (a *Allowlist) Identify(r *http.Request) (Identity, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return Identity{}, false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return Identity{}, false
	}
	id, ok := a.byAddr[ip.Unmap()]
	return id, ok
}
