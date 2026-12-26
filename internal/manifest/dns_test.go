// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
)

const dnsFleet = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, edge: true, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, edge: true, promoted_marker: docker/standby/PROMOTED}
  prometheus: {tailnet: 100.64.0.3, public: 192.0.2.3, role: worker}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas], receive: {containers: {hub: [hub-support]}}}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a, edge: {hostnames: [git.example.dev]}}
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b, edge: {hostnames: [status.example.dev, support.example.dev]}}
  ntfy: {compose: docker/ntfy, live: [atlas, heracles], failover: none, edge: {hostnames: [ntfy.example.dev]}}
dns:
  targets:
    - {name: edge1.example.dev, group: a}
    - {name: edge2.example.dev, group: b}
    - {name: live.example.dev, hosts: [atlas, heracles], decider: prometheus, check: "https://pages.example.dev/"}
  default: live.example.dev
  names: [example.dev, "*.example.dev", pages.example.dev]
  overrides: {status.example.dev: live.example.dev}
`

func TestEveryPublicNameHasItsTarget(t *testing.T) {
	m := parse(t, dnsFleet)
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	names, err := m.DNSNames()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"git.example.dev":     "edge1.example.dev", // group A's service follows group A
		"support.example.dev": "edge2.example.dev", // the hub is group B's
		"status.example.dev":  "live.example.dev",  // ... but its status page is overridden to live
		"ntfy.example.dev":    "live.example.dev",  // in no group: the default
		"example.dev":         "live.example.dev",
		"*.example.dev":       "live.example.dev",
		"pages.example.dev":   "live.example.dev",
	}
	if len(names) != len(want) {
		t.Errorf("names: %v", names)
	}
	for n, tg := range want {
		if names[n] != tg {
			t.Errorf("%s -> %q, want %q", n, names[n], tg)
		}
	}
	if m.DNS.TargetTTL() != 60 || m.DNS.DNSTokenPath() != ".config/hermes/cloudflare-dns-token" {
		t.Errorf("defaults: %d %s", m.DNS.TargetTTL(), m.DNS.DNSTokenPath())
	}
}

func TestTheDNSSectionIsChecked(t *testing.T) {
	for name, c := range map[string]struct{ from, to, want string }{
		"a group and hosts":           {"{name: edge1.example.dev, group: a}", "{name: edge1.example.dev, group: a, hosts: [atlas]}", "exactly one of group and hosts"},
		"an unknown group":            {"group: a}", "group: z}", `no failover group "z"`},
		"a decider among its hosts":   {"decider: prometheus,", "decider: atlas,", "must see them from outside"},
		"a non-edge host":             {"hosts: [atlas, heracles]", "hosts: [atlas, prometheus]", "not an edge host"},
		"a default that is no target": {"default: live.example.dev", "default: nope.example.dev", "dns.default"},
		"a name twice":                {"names: [example.dev,", "names: [git.example.dev, example.dev,", "named twice"},
		"an override of nothing":      {"overrides: {status.example.dev:", "overrides: {nothing.example.dev:", "no service or dns.names has that name"},
		"a bad ttl":                   {"default: live.example.dev", "default: live.example.dev\n  ttl: 5", "dns.ttl"},
		"a live target with no check": {`, check: "https://pages.example.dev/"}`, "}", "an https:// URL"},
		"a check on a group's target": {"{name: edge1.example.dev, group: a}", "{name: edge1.example.dev, group: a, check: \"https://x.example.dev/\"}", "takes no decider, check or mode"},
		"an unknown mode":             {`check: "https://pages.example.dev/"}`, `check: "https://pages.example.dev/", mode: maybe}`, "dns.targets[2].mode"},
		"a target as a name":          {"names: [example.dev,", "names: [live.example.dev, example.dev,", "a target is not also a name"},
		"private IP on group target":  {"atlas: {tailnet: 100.64.0.1, public: 192.0.2.1,", "atlas: {tailnet: 100.64.0.1, public: 10.0.0.1,", "public IPv4"},
		"IPv6 on group target":        {"atlas: {tailnet: 100.64.0.1, public: 192.0.2.1,", "atlas: {tailnet: 100.64.0.1, public: 2001:db8::1,", "public IPv4"},
		"loopback on live target":     {"heracles: {tailnet: 100.64.0.2, public: 192.0.2.2,", "heracles: {tailnet: 100.64.0.2, public: 127.0.0.1,", "public IPv4"},
		"tailnet IP on live target":   {"heracles: {tailnet: 100.64.0.2, public: 192.0.2.2,", "heracles: {tailnet: 100.64.0.2, public: 100.64.0.99,", "public IPv4"},
	} {
		y := strings.Replace(dnsFleet, c.from, c.to, 1)
		if y == dnsFleet {
			t.Fatalf("%s: the edit did not apply", name)
		}
		if err := parse(t, y).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
