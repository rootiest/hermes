// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"slices"

	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// defaultReleasePort is the port of the approval page.
const defaultReleasePort = 8422

// apiPort is the port of every host's API, which the page may not take.
const apiPort = 8421

// Release is how a deploy is approved with a passkey instead of the owner's hardware token at the workstation (docs/passkey-deploys.md). Without it no
// host takes a release over the API.
type Release struct {
	Site  string   `yaml:"site"`           // the approval page's host name (https, no port): the passkeys are bound to it
	Hosts []string `yaml:"hosts"`          // the hosts that serve the page
	Port  int      `yaml:"port,omitempty"` // the page's port on each host's tailnet address, default 8422
	From  []string `yaml:"from"`           // the devices that may send a release: the owner's workstations
}

// ListenPort is the port of the page.
func (r Release) ListenPort() int {
	if r.Port != 0 {
		return r.Port
	}
	return defaultReleasePort
}

func (m *Manifest) validateRelease(add func(string, string, ...any)) {
	r := m.Release
	if r == nil {
		return
	}
	if !trust.SiteRE.MatchString(r.Site) {
		add("release.site", "must be the approval page's host name, lower-case and without a scheme or port, got %q", r.Site)
	}
	if len(r.Hosts) == 0 {
		add("release.hosts", "at least one host is required")
	}
	if r.Port < 0 || r.Port > 65535 || r.ListenPort() == apiPort {
		add("release.port", "must be a port number other than the API's (%d), got %d", apiPort, r.Port)
	}
	for i, h := range r.Hosts {
		host, ok := m.Hosts[h]
		switch {
		case !ok:
			add("release.hosts", "%q is not a host of this manifest", h)
		case !host.ServesAPI():
			add("release.hosts", "cannot include %s, a %s host", h, PlatformHAOS)
		case host.HeartbeatPort == r.ListenPort():
			add("release.port", "%d is %s's heartbeat port", r.ListenPort(), h)
		}
		if slices.Contains(r.Hosts[:i], h) {
			add("release.hosts", "%q is listed twice", h)
		}
	}
	if len(r.From) == 0 {
		add("release.from", "at least one device is required")
	}
	for i, d := range r.From {
		if _, ok := m.Devices[d]; !ok {
			add("release.from", "%q is not a device of this manifest", d)
		}
		if slices.Contains(r.From[:i], d) {
			add("release.from", "%q is listed twice", d)
		}
	}
}
