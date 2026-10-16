// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"net"
	"net/netip"
	"sort"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Self finds which manifest host this machine is: the one whose tailnet address is on a local interface. It returns "" if none match.
func Self(m *manifest.Manifest) string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var local []netip.Addr
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(ipn.IP); ok {
				local = append(local, ip.Unmap())
			}
		}
	}
	return selfFrom(m, local)
}

func selfFrom(m *manifest.Manifest, local []netip.Addr) string {
	names := make([]string, 0, len(m.Hosts))
	for n := range m.Hosts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		want, err := netip.ParseAddr(m.Hosts[n].Tailnet)
		if err != nil {
			continue
		}
		for _, l := range local {
			if l == want {
				return n
			}
		}
	}
	return ""
}
