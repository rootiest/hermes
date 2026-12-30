// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
)

const haosBase = "version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness}\n  b: {tailnet: 100.64.0.2, role: worker}\n"

func TestPlatformValidation(t *testing.T) {
	for name, c := range map[string]struct{ yaml, want string }{
		"good":             {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos, heartbeat_port: 8098, checks: {mq: {kind: mqtt, target: \"127.0.0.1:1883\"}, bt: {kind: bluetooth, target: supervisor}, dv: {kind: devices, target: supervisor}}}\nservices: {}\nnetprobe: {hosts: [t]}\n", ""},
		"unknown":          {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: talos}\nservices: {}\n", "hosts.t.platform: must be haos or unset"},
		"worker":           {haosBase + "  t: {tailnet: 100.64.0.9, role: worker, platform: haos}\nservices: {}\n", "hosts.t.role: a haos host must be standalone"},
		"units":            {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos, units: [x.service]}\nservices: {}\n", "hosts.t.units: not on a haos host"},
		"signed reads":     {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos, require_signed_reads: true}\nservices: {}\n", "hosts.t.require_signed_reads: not on a haos host"},
		"maintenance":      {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos, maintenance: {}}\nservices: {}\n", "hosts.t.maintenance: not on a haos host"},
		"docker check":     {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos, checks: {z: {kind: z2m, target: zigbee2mqtt}}}\nservices: {}\n", "z2m needs Docker"},
		"bluetooth by URL": {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos, checks: {bt: {kind: bluetooth, target: \"http://127.0.0.1:8123\"}}}\nservices: {}\n", "needs the target supervisor"},
		"devices by URL":   {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos, checks: {dv: {kind: devices, target: \"http://127.0.0.1:8123\"}}}\nservices: {}\n", "devices on a haos host needs the target supervisor"},
		"service home":     {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos}\nservices:\n  s: {compose: s, home: t}\n", "services.s: cannot run on t"},
		"status page":      {haosBase + "  t: {tailnet: 100.64.0.9, role: standalone, platform: haos}\nservices: {}\nstatus_page: {hosts: [a, t], secret: s}\n", "status_page.hosts: cannot include t"},
	} {
		m, err := Parse(strings.NewReader(c.yaml))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err = m.Validate()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestServesAPI(t *testing.T) {
	if !(Host{}).ServesAPI() || (Host{Platform: PlatformHAOS}).ServesAPI() || !(Host{Platform: PlatformHAOS}).HAOS() {
		t.Error("ServesAPI/HAOS")
	}
}
