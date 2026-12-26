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
	// Channels are the ways the owner can be asked and told how it ended, by the names a deploy chooses them with (NOTIFY=): each is sent by a route of its own.
	// Without them both go by the severity's route.
	Channels map[string]string `yaml:"channels,omitempty"`
	Notify   []string          `yaml:"notify,omitempty"` // the channels of a deploy that chooses none
	// Couriers are the hosts that pass an approved release on to the Home Assistant OS hosts, which serve no API, once every other host runs it: the first
	// one does, and each next one steps in when those before it did not (docs/haos.md).
	Couriers []string `yaml:"couriers,omitempty"`
}

// AllChannels is what a deploy says for every channel, so no channel is called that.
const AllChannels = "all"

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
	for i, h := range r.Couriers {
		if host, ok := m.Hosts[h]; !ok {
			add("release.couriers", "%q is not a host of this manifest", h)
		} else if !host.ServesAPI() {
			add("release.couriers", "cannot include %s, a %s host: it is one that gets its releases from them", h, PlatformHAOS)
		}
		if slices.Contains(r.Couriers[:i], h) {
			add("release.couriers", "%q is listed twice", h)
		}
	}
	for _, c := range sortedKeys(r.Channels) {
		where := "release.channels." + c
		if !nameRE.MatchString(c) || c == AllChannels {
			add(where, "the name must match %s and not be %q", nameRE, AllChannels)
		}
		var routes map[string]NotifyRoute
		if m.Notifications != nil {
			routes = m.Notifications.Routes
		}
		if _, ok := routes[r.Channels[c]]; !ok {
			add(where, "%q is not a route of notifications.routes", r.Channels[c])
		}
	}
	switch {
	case len(r.Channels) > 0 && len(r.Notify) == 0:
		add("release.notify", "at least one of release.channels is required: the ones a deploy that chooses none uses")
	case len(r.Channels) == 0 && len(r.Notify) > 0:
		add("release.notify", "needs release.channels")
		return
	}
	for i, c := range r.Notify {
		if _, ok := r.Channels[c]; !ok {
			add("release.notify", "%q is not one of release.channels", c)
		}
		if slices.Contains(r.Notify[:i], c) {
			add("release.notify", "%q is listed twice", c)
		}
	}
}
