// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// DefaultTailscaleSocket is tailscaled's local API socket. Its read-only calls, whois among them, are open to any local user.
const DefaultTailscaleSocket = "/var/run/tailscale/tailscaled.sock"

// WhoIs is the part of tailscaled's whois answer the check uses: which node is behind an address.
type WhoIs struct {
	Node struct {
		Name         string   `json:"Name"`
		ComputedName string   `json:"ComputedName"`
		Tags         []string `json:"Tags"`
		Addresses    []string `json:"Addresses"` // CIDR strings: 100.64.0.1/32
	} `json:"Node"`
	UserProfile struct {
		LoginName string `json:"LoginName"`
	} `json:"UserProfile"`
}

// WhoIsFunc asks who is behind a remote address ("ip:port"). It errors for an address that is not a tailnet node.
type WhoIsFunc func(ctx context.Context, remoteAddr string) (*WhoIs, error)

// LocalClient talks to tailscaled's local API over its Unix socket.
type LocalClient struct {
	hc *http.Client
}

// NewLocalClient returns a client for the tailscaled socket.
func NewLocalClient(socket string) *LocalClient {
	return &LocalClient{hc: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}}
}

// WhoIs implements WhoIsFunc.
func (c *LocalClient) WhoIs(ctx context.Context, remoteAddr string) (*WhoIs, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/whois?addr="+url.QueryEscape(remoteAddr), nil)
	if err != nil {
		return nil, err
	}
	req.Host = "local-tailscaled.sock" // the local API insists on this Host value
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tailscaled: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("tailscaled whois %s: %s %s", remoteAddr, resp.Status, strings.TrimSpace(string(b)))
	}
	var w WhoIs
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return nil, fmt.Errorf("tailscaled whois: %w", err)
	}
	return &w, nil
}

// TailscaleAuth identifies callers through tailscaled's whois and fails closed: any doubt is a refusal.
//
//   - a node carrying the access tag AND an address that is a manifest host's tailnet address is that host;
//   - an untagged node owned by the owner's login is a device, and so is a node carrying one of the device tags (and not the access tag);
//   - everything else (another tag, another owner, an unknown node, tailscaled unavailable) is refused.
type TailscaleAuth struct {
	WhoIs      WhoIsFunc
	Tag        string
	Owner      string
	DeviceTags []string

	hostByAddr map[netip.Addr]string
}

// NewTailscaleAuth builds the check from the manifest's access block (which must be set) and a whois function.
func NewTailscaleAuth(m *manifest.Manifest, who WhoIsFunc) *TailscaleAuth {
	a := &TailscaleAuth{WhoIs: who, Tag: m.Access.Tag, Owner: m.Access.Owner, DeviceTags: m.Access.DeviceTags, hostByAddr: map[netip.Addr]string{}}
	for name, h := range m.Hosts {
		if ip, err := netip.ParseAddr(h.Tailnet); err == nil {
			a.hostByAddr[ip.Unmap()] = name
		}
	}
	return a
}

// Identify implements Authorizer.
func (a *TailscaleAuth) Identify(r *http.Request) (Identity, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	w, err := a.WhoIs(ctx, r.RemoteAddr)
	if err != nil {
		log.Printf("api: identity lookup for %s failed (refusing): %v", r.RemoteAddr, err)
		return Identity{}, false
	}
	if len(w.Node.Tags) > 0 {
		for _, t := range w.Node.Tags {
			if t != a.Tag {
				continue
			}
			for _, cidr := range w.Node.Addresses {
				if p, err := netip.ParsePrefix(cidr); err == nil {
					if name, ok := a.hostByAddr[p.Addr().Unmap()]; ok {
						return Identity{Name: name, Kind: "host"}, true
					}
				}
			}
			log.Printf("api: %s carries %s but its address is not a host in the manifest (refusing)", r.RemoteAddr, a.Tag)
			return Identity{}, false
		}
		for _, t := range w.Node.Tags {
			if slices.Contains(a.DeviceTags, t) {
				return Identity{Name: nodeName(w), Kind: "device"}, true
			}
		}
		return Identity{}, false // tagged, but not with our tags: not ours, and not a person's device
	}
	if a.Owner != "" && strings.EqualFold(w.UserProfile.LoginName, a.Owner) {
		return Identity{Name: nodeName(w), Kind: "device"}, true
	}
	return Identity{}, false
}

func nodeName(w *WhoIs) string {
	if w.Node.ComputedName != "" {
		return w.Node.ComputedName
	}
	return strings.TrimSuffix(w.Node.Name, ".")
}
