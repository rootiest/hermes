// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"fmt"
	"net/netip"
	"net/url"
	"sort"
	"strings"
)

// DNS is how Hermes points the public names at the hosts itself, in place of Cloudflare's load balancers (docs/flip.md). Every public name is a
// CNAME to a target, and only the targets' A records ever change: a group's target follows the group's owner (a promotion and a failback move
// it), and a live target follows the first healthy edge host (its decider moves it, with no one asked: what is behind it moves no data).
type DNS struct {
	// Token is the file of the Cloudflare token that may edit the zones' records, relative to the home directory (default
	// .config/hermes/cloudflare-dns-token). Only the hosts that move a target have one.
	Token string `yaml:"token,omitempty"`
	// TTL is the targets' A records' time to live in seconds (default 60). The names' CNAMEs never change and keep Cloudflare's automatic TTL.
	TTL     int         `yaml:"ttl,omitempty"`
	Targets []DNSTarget `yaml:"targets"`
	// Default is the target of a name that follows no group: a live service's, a Caddy-only route's, the wildcard's.
	Default string `yaml:"default"`
	// Names are the public names that are not a service's hostnames (apexes, the wildcard, routes Caddy serves itself); they go to Default unless
	// Overrides says otherwise.
	Names []string `yaml:"names,omitempty"`
	// Overrides point a name at another target than the rule gives it (the hub's status page is live while its support desk follows group B).
	Overrides map[string]string `yaml:"overrides,omitempty"`
}

// DNSTarget is one target name. Exactly one of Group and Hosts.
type DNSTarget struct {
	Name string `yaml:"name"`
	// Group is the failover group whose owner the target points at.
	Group string `yaml:"group,omitempty"`
	// Hosts are the edge hosts a live target may point at, in order of preference; Decider is the host that moves it (one that is not among them,
	// so that it sees them both from outside).
	Hosts   []string `yaml:"hosts,omitempty"`
	Decider string   `yaml:"decider,omitempty"`
	// Check is the https URL a live target's decider (and the witnesses) fetch at each of its hosts' public address: a route Caddy answers for
	// every edge alike, so that it says whether that edge serves. Up is an answer under 400 within 10 s.
	Check string `yaml:"check,omitempty"`
	// Mode is what a live target's decider does: on (moves the record), dry-run (says what it would do; the default) or off (does not watch).
	Mode string `yaml:"mode,omitempty"`
}

// LiveMode is a live target's mode (dry-run when the manifest says nothing).
func (t DNSTarget) LiveMode() string {
	if t.Mode == "" {
		return ModeDryRun
	}
	return t.Mode
}

// DefaultDNSToken is the DNS token's file when the manifest names none; DefaultDNSTTL the targets' TTL.
const (
	DefaultDNSToken = ".config/hermes/cloudflare-dns-token"
	DefaultDNSTTL   = 60
)

// DNSTokenPath is the DNS token's file, relative to the home directory unless absolute.
func (d *DNS) DNSTokenPath() string {
	if d == nil || d.Token == "" {
		return DefaultDNSToken
	}
	return d.Token
}

// TargetTTL is the targets' TTL.
func (d *DNS) TargetTTL() int {
	if d == nil || d.TTL == 0 {
		return DefaultDNSTTL
	}
	return d.TTL
}

// Target is the target of that name, if it is one.
func (d *DNS) Target(name string) (DNSTarget, bool) {
	if d != nil {
		for _, t := range d.Targets {
			if t.Name == name {
				return t, true
			}
		}
	}
	return DNSTarget{}, false
}

// GroupTarget is the target that follows the group ("" when none does).
func (d *DNS) GroupTarget(group string) string {
	if d != nil {
		for _, t := range d.Targets {
			if t.Group != "" && t.Group == group {
				return t.Name
			}
		}
	}
	return ""
}

// DNSNames are the public names and the target each points at: a service's hostnames go to its group's target when its group has one, else to
// the default; the extra names to the default; Overrides last. An error is a name given twice.
func (m *Manifest) DNSNames() (map[string]string, error) {
	d := m.DNS
	if d == nil {
		return nil, nil
	}
	out := map[string]string{}
	from := map[string]string{}
	put := func(name, target, why string) error {
		if prev, ok := from[name]; ok {
			return fmt.Errorf("%s is named twice (%s and %s)", name, prev, why)
		}
		out[name], from[name] = target, why
		return nil
	}
	for _, id := range sortedKeys(m.Services) {
		s := m.Services[id]
		if s.Edge == nil {
			continue
		}
		target := d.Default
		if t := d.GroupTarget(m.Membership(id).Group); t != "" {
			target = t
		}
		for _, h := range s.Edge.Hostnames {
			if err := put(h, target, "services."+id); err != nil {
				return nil, err
			}
		}
	}
	for _, n := range d.Names {
		if err := put(n, d.Default, "dns.names"); err != nil {
			return nil, err
		}
	}
	for n, t := range d.Overrides {
		if _, ok := out[n]; !ok {
			return nil, fmt.Errorf("dns.overrides.%s: no service or dns.names has that name", n)
		}
		out[n] = t
	}
	return out, nil
}

// SortedDNSNames are DNSNames' names in order.
func SortedDNSNames(names map[string]string) []string {
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func validDNSName(n string) bool {
	return hostnameRE.MatchString(strings.TrimPrefix(n, "*."))
}

func (m *Manifest) validateDNS(add func(string, string, ...any)) {
	d := m.DNS
	if d == nil {
		return
	}
	if d.Token != "" {
		if err := checkDirPath(d.Token); err != nil {
			add("dns.token", "%v", err)
		}
	}
	if d.TTL != 0 && (d.TTL < 30 || d.TTL > 86400) {
		add("dns.ttl", "must be 30 to 86400 seconds, got %d", d.TTL)
	}
	if len(d.Targets) == 0 {
		add("dns.targets", "at least one target")
	}
	seen := map[string]bool{}
	for i, t := range d.Targets {
		where := fmt.Sprintf("dns.targets[%d]", i)
		if !hostnameRE.MatchString(t.Name) {
			add(where+".name", "not a host name: %q", t.Name)
		}
		if seen[t.Name] {
			add(where+".name", "%s is a target twice", t.Name)
		}
		seen[t.Name] = true
		switch {
		case (t.Group == "") == (len(t.Hosts) == 0):
			add(where, "names exactly one of group and hosts")
		case t.Group != "":
			g, ok := m.FailoverGroups[t.Group]
			switch {
			case !ok:
				add(where+".group", "no failover group %q", t.Group)
			case g.Drill:
				add(where+".group", "group %s is a drill group: it has no public name", t.Group)
			default:
				for _, h := range append([]string{g.Home}, g.Backups...) {
					pub := m.Hosts[h].Public
					if pub == "" {
						add(where+".group", "%s (of group %s) has no public address to point at", h, t.Group)
					} else if ip, err := netip.ParseAddr(pub); err == nil && !isPublicIPv4(ip) {
						add(where+".group", "%s (of group %s) needs a public IPv4 address to point at, got %q", h, t.Group, pub)
					}
				}
			}
			if t.Decider != "" || t.Check != "" || t.Mode != "" {
				add(where, "a group's target is moved by the group's decider: it takes no decider, check or mode")
			}
		default:
			for _, h := range t.Hosts {
				if hh, ok := m.Hosts[h]; !ok {
					add(where+".hosts", "unknown host %q", h)
				} else if !hh.Edge || hh.Public == "" {
					add(where+".hosts", "%s is not an edge host with a public address", h)
				} else if ip, err := netip.ParseAddr(hh.Public); err == nil && !isPublicIPv4(ip) {
					add(where+".hosts", "%s needs a public IPv4 address, got %q", h, hh.Public)
				}
			}
			if _, ok := m.Hosts[t.Decider]; !ok {
				add(where+".decider", "a live target needs its decider, a host (got %q)", t.Decider)
			}
			for _, h := range t.Hosts {
				if h == t.Decider {
					add(where+".decider", "%s is one of the hosts it would move the target between: the decider must see them from outside", h)
				}
			}
			if u, err := url.Parse(t.Check); err != nil || u.Scheme != "https" || u.Host == "" || u.Port() != "" {
				add(where+".check", "a live target needs an https:// URL on the default port, got %q", t.Check)
			}
			switch t.Mode {
			case "", ModeOff, ModeDryRun, ModeOn:
			default:
				add(where+".mode", "must be off, dry-run or on, got %q", t.Mode)
			}
		}
	}
	if _, ok := d.Target(d.Default); !ok {
		add("dns.default", "must be one of the targets, got %q", d.Default)
	}
	for _, n := range d.Names {
		if !validDNSName(n) {
			add("dns.names", "not a host name: %q", n)
		}
		if seen[n] {
			add("dns.names", "%s is a target: a target is not also a name", n)
		}
	}
	for n, t := range d.Overrides {
		if _, ok := d.Target(t); !ok {
			add("dns.overrides."+n, "must be one of the targets, got %q", t)
		}
	}
	if _, err := m.DNSNames(); err != nil {
		add("dns", "%v", err)
	}
}
