// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
	"time"
)

const netMQTT = "notifiers:\n  mq: {kind: mqtt, topic: rootiest/failover/alert, endpoints: [\"mqtt://100.64.0.1:1883\"], user: \"hermes-{host}\", secret: mqtt-password}\n" +
	"  mm: {kind: mattermost, endpoints: [\"http://100.64.0.1:8065\"], secret: hook}\n"

func TestNetProbeValidation(t *testing.T) {
	for name, c := range map[string]struct{ yaml, want string }{
		"good, defaults":  {statusBase + "netprobe: {hosts: [a, b]}\n", ""},
		"good, all":       {statusBase + netMQTT + "netprobe: {hosts: [a], every: 2m, anchors: [\"1.1.1.1:443\", 9.9.9.9, gateway], ip_sources: [\"https://x.example/cdn-cgi/trace\"], mqtt: {notifier: mq, topic: \"net/{host}\"}, speed: {every: 6h, download_mb: 50, upload_mb: 20}}\n", ""},
		"no hosts":        {statusBase + "netprobe: {hosts: []}\n", "netprobe.hosts: at least one host"},
		"unknown host":    {statusBase + "netprobe: {hosts: [c]}\n", "not a host"},
		"twice":           {statusBase + "netprobe: {hosts: [a, a]}\n", "listed twice"},
		"too often":       {statusBase + "netprobe: {hosts: [a], every: 5s}\n", "netprobe.every"},
		"bad anchor":      {statusBase + "netprobe: {hosts: [a], anchors: [one.one.one.one]}\n", "netprobe.anchors"},
		"bad port":        {statusBase + "netprobe: {hosts: [a], anchors: [\"1.1.1.1:0\"]}\n", "bad port"},
		"anchor twice":    {statusBase + "netprobe: {hosts: [a], anchors: [gateway, gateway]}\n", "listed twice"},
		"http source":     {statusBase + "netprobe: {hosts: [a], ip_sources: [\"http://1.1.1.1/cdn-cgi/trace\"]}\n", "netprobe.ip_sources"},
		"no notifier":     {statusBase + netMQTT + "netprobe: {hosts: [a], mqtt: {}}\n", "netprobe.mqtt.notifier: is required"},
		"unknown":         {statusBase + netMQTT + "netprobe: {hosts: [a], mqtt: {notifier: nope}}\n", "unknown notifier"},
		"not mqtt":        {statusBase + netMQTT + "netprobe: {hosts: [a], mqtt: {notifier: mm}}\n", "not mqtt"},
		"wildcard topic":  {statusBase + netMQTT + "netprobe: {hosts: [a], mqtt: {notifier: mq, topic: \"hosts/+\"}}\n", "netprobe.mqtt.topic"},
		"alert topic":     {statusBase + netMQTT + "netprobe: {hosts: [a], mqtt: {notifier: mq, topic: rootiest/failover/alert}}\n", "the notifier's own topic"},
		"speed too often": {statusBase + "netprobe: {hosts: [a], speed: {every: 10m}}\n", "netprobe.speed.every"},
		"speed too big":   {statusBase + "netprobe: {hosts: [a], speed: {download_mb: 5000}}\n", "netprobe.speed.download_mb"},
		"speed http":      {statusBase + "netprobe: {hosts: [a], speed: {url: \"http://speed.example\"}}\n", "netprobe.speed.url"},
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

func TestNetProbeDefaults(t *testing.T) {
	var p NetProbe
	if p.Interval() != time.Minute || len(p.AnchorList()) != 3 || len(p.IPSourceList()) != 2 {
		t.Errorf("defaults: %v %v %v", p.Interval(), p.AnchorList(), p.IPSourceList())
	}
	if got := (NetProbeMQTT{}).TopicFor("atlas"); got != "rootiest/hosts/atlas" {
		t.Errorf("default topic %q", got)
	}
	if (*NetProbe)(nil).Runs("a") || !(&NetProbe{Hosts: []string{"a"}}).Runs("a") {
		t.Error("Runs")
	}
	down, up := NetProbeSpeed{}.Sizes()
	if down != 25<<20 || up != 10<<20 || (NetProbeSpeed{}).Interval() != 6*time.Hour || (NetProbeSpeed{}).Endpoint() != DefaultSpeedURL {
		t.Errorf("speed defaults %d %d", down, up)
	}
}
