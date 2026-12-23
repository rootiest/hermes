// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
)

const releaseBase = `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness, heartbeat_port: 8099}
  b: {tailnet: 100.64.0.2, role: worker}
  h: {tailnet: 100.64.0.3, role: standalone, platform: haos, heartbeat_port: 8099}
devices:
  desk: {tailnet: 100.64.0.9}
services: {}
`

func TestReleaseValidation(t *testing.T) {
	for name, c := range map[string]struct{ section, want string }{
		"good":                 {"{site: hermes.example.org, hosts: [a, b], from: [desk]}", ""},
		"no section":           {"", ""},
		"a url":                {"{site: 'https://hermes.example.org', hosts: [a], from: [desk]}", "release.site"},
		"a site with a port":   {"{site: 'hermes.example.org:8443', hosts: [a], from: [desk]}", "release.site"},
		"no hosts":             {"{site: hermes.example.org, from: [desk]}", "release.hosts"},
		"an unknown host":      {"{site: hermes.example.org, hosts: [z], from: [desk]}", "not a host"},
		"a host twice":         {"{site: hermes.example.org, hosts: [a, a], from: [desk]}", "listed twice"},
		"a haos host":          {"{site: hermes.example.org, hosts: [h], from: [desk]}", "haos"},
		"the API's port":       {"{site: hermes.example.org, hosts: [a], port: 8421, from: [desk]}", "release.port"},
		"the heartbeat's port": {"{site: hermes.example.org, hosts: [a], port: 8099, from: [desk]}", "heartbeat port"},
		"from nowhere":         {"{site: hermes.example.org, hosts: [a]}", "release.from"},
		"from a host":          {"{site: hermes.example.org, hosts: [a], from: [b]}", "not a device"},
	} {
		y := releaseBase
		if c.section != "" {
			y += "release: " + c.section + "\n"
		}
		m, err := Parse(strings.NewReader(y))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err = m.Validate()
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if p := (Release{}).ListenPort(); p != 8422 {
		t.Errorf("default port %d", p)
	}
}
