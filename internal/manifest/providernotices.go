// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"time"
)

// ProviderNotices is the watch on the hosting providers' maintenance feeds (docs/provider-notices.md).
type ProviderNotices struct {
	// Hosts read the feeds, each with the provider-notices task. The first that works tells the owner; the others stand in for it.
	Hosts []string `yaml:"hosts"`
	// TimeZone is the IANA zone times are told in (default UTC).
	TimeZone  string                    `yaml:"time_zone,omitempty"`
	Providers map[string]NoticeProvider `yaml:"providers"`
}

// NoticeProvider is one provider's feed and how it is read. The patterns are Go regular expressions.
type NoticeProvider struct {
	Name   string `yaml:"name"`             // as a person writes it
	Feed   string `yaml:"feed"`             // https URL of an Atom feed
	Match  string `yaml:"match"`            // titles that are about maintenance
	Ignore string `yaml:"ignore,omitempty"` // of those, the ones that are not about a server
	Node   string `yaml:"node,omitempty"`   // the names it gives its machines (ASH124KVM)
	// Locations are its data centres: a name of ours, and what the notices call it. List every one, also those with no server of ours: a notice that names
	// none of them is told for every host at the provider.
	Locations map[string]string `yaml:"locations,omitempty"`
}

// HostProvider is where a host is hosted.
type HostProvider struct {
	Name     string `yaml:"name"`               // one of provider_notices.providers
	Location string `yaml:"location,omitempty"` // one of its locations
	Node     string `yaml:"node,omitempty"`     // the provider's name for the machine it runs on, when known
}

func (m *Manifest) validateProviderNotices(add func(string, string, ...any)) {
	const at = "provider_notices"
	n := m.ProviderNotices
	for _, h := range sortedKeys(m.Hosts) {
		mt := m.Hosts[h].Maintenance
		if mt != nil && mt.ProviderNotices != nil && (n == nil || !slices.Contains(n.Hosts, h)) {
			add("hosts."+h+".maintenance.provider-notices", "%s is not in provider_notices.hosts", h)
		}
		p := m.Hosts[h].Provider
		if p == nil {
			continue
		}
		where := "hosts." + h + ".provider"
		if n == nil {
			add(where, "needs the provider_notices section")
			continue
		}
		np, ok := n.Providers[p.Name]
		if !ok {
			add(where+".name", "must be one of provider_notices.providers, got %q", p.Name)
			continue
		}
		if _, ok := np.Locations[p.Location]; p.Location != "" && !ok {
			add(where+".location", "must be one of %s's locations, got %q", p.Name, p.Location)
		}
		if p.Node != "" {
			if re, err := regexp.Compile(np.Node); np.Node == "" || err == nil && re.FindString(p.Node) != p.Node {
				add(where+".node", "is not a name %s.providers.%s.node finds, got %q", at, p.Name, p.Node)
			}
		}
	}
	if n == nil {
		return
	}
	if len(n.Hosts) == 0 {
		add(at+".hosts", "at least one host is required")
	}
	seen := map[string]bool{}
	for i, h := range n.Hosts {
		where := fmt.Sprintf("%s.hosts[%d]", at, i)
		hh, ok := m.Hosts[h]
		switch {
		case !ok:
			add(where, "%q is not a host", h)
		case seen[h]:
			add(where, "%q is listed twice", h)
		case hh.Maintenance == nil || hh.Maintenance.ProviderNotices == nil:
			add(where, "%s needs the task hosts.%s.maintenance.provider-notices", h, h)
		case !hh.ServesAPI():
			add(where, "%s serves no API, which the other hosts ask", h)
		}
		seen[h] = true
	}
	if n.TimeZone != "" {
		if _, err := time.LoadLocation(n.TimeZone); err != nil {
			add(at+".time_zone", "%v", err)
		}
	}
	if len(n.Providers) == 0 {
		add(at+".providers", "at least one provider is required")
	}
	for _, id := range sortedKeys(n.Providers) {
		p := n.Providers[id]
		where := at + ".providers." + id
		if !nameRE.MatchString(id) {
			add(where, "name must match %s", nameRE)
		}
		if p.Name == "" {
			add(where+".name", "is required")
		}
		if u, err := url.Parse(p.Feed); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			add(where+".feed", "must be an https URL without credentials, got %q", p.Feed)
		}
		if p.Match == "" {
			add(where+".match", "is required: which titles are about maintenance")
		}
		pattern := func(field, re string) {
			if re == "" {
				return
			}
			if r, err := regexp.Compile(re); err != nil {
				add(where+"."+field, "%v", err)
			} else if r.MatchString("") {
				add(where+"."+field, "matches everything")
			}
		}
		pattern("match", p.Match)
		pattern("ignore", p.Ignore)
		pattern("node", p.Node)
		for _, l := range sortedKeys(p.Locations) {
			if !nameRE.MatchString(l) {
				add(where+".locations."+l, "name must match %s", nameRE)
			}
			if p.Locations[l] == "" {
				add(where+".locations."+l, "is required: what the notices call it")
			}
			pattern("locations."+l, p.Locations[l])
		}
	}
}
