// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// NetProbe is the connectivity probe (docs/netprobe.md, hermes #335): each listed host measures its public IP and how well it reaches a few anchors, serves
// the last result on its heartbeat port and, with MQTT, publishes it retained under a presence topic the broker marks offline when the host drops.
type NetProbe struct {
	// Hosts are the hosts that run the probe; each must be a host of this manifest.
	Hosts []string `yaml:"hosts"`
	Every string   `yaml:"every,omitempty"` // a Go duration between 30s and 1h, default 1m
	// Anchors are what latency is measured to: "host:port" is timed as a TCP connect (no privilege needed), a bare address is pinged (ICMP, only where
	// net.ipv4.ping_group_range lets the account), and "gateway" pings the host's default gateway. Default: 1.1.1.1:443, 8.8.8.8:443 and gateway.
	Anchors []string `yaml:"anchors,omitempty"`
	// IPSources are https URLs answering in Cloudflare's /cdn-cgi/trace format (an "ip=" line), tried in turn. Default: 1.1.1.1's, then 1.0.0.1's.
	IPSources []string      `yaml:"ip_sources,omitempty"`
	MQTT      *NetProbeMQTT `yaml:"mqtt,omitempty"`
	// Speed turns on a speed test now and then; nil: none. It runs in the probe's own loop, so latency is never measured while it runs.
	Speed *NetProbeSpeed `yaml:"speed,omitempty"`
}

// NetProbeSpeed is the speed test: a download and an upload of a fixed size from an endpoint speaking Cloudflare's speed-test API.
type NetProbeSpeed struct {
	Every      string `yaml:"every,omitempty"`       // a Go duration of at least 1h, default 6h
	DownloadMB int    `yaml:"download_mb,omitempty"` // default 25, at most 500
	UploadMB   int    `yaml:"upload_mb,omitempty"`   // default 10, at most 200
	URL        string `yaml:"url,omitempty"`         // default https://speed.cloudflare.com
}

// Speed test defaults.
const (
	DefaultSpeedEvery      = 6 * time.Hour
	DefaultSpeedDownloadMB = 25
	DefaultSpeedUploadMB   = 10
	DefaultSpeedURL        = "https://speed.cloudflare.com"
)

// Interval is how often the speed test runs.
func (s NetProbeSpeed) Interval() time.Duration {
	if d, err := time.ParseDuration(s.Every); err == nil && d > 0 {
		return d
	}
	return DefaultSpeedEvery
}

// Sizes are the download and upload sizes in bytes.
func (s NetProbeSpeed) Sizes() (down, up int64) {
	d, u := s.DownloadMB, s.UploadMB
	if d <= 0 {
		d = DefaultSpeedDownloadMB
	}
	if u <= 0 {
		u = DefaultSpeedUploadMB
	}
	return int64(d) << 20, int64(u) << 20
}

// Endpoint is the speed-test URL.
func (s NetProbeSpeed) Endpoint() string {
	if s.URL != "" {
		return s.URL
	}
	return DefaultSpeedURL
}

// NetProbeMQTT says where the probe publishes. The broker, user and password are an mqtt notifier's: the probe has no credentials of its own.
type NetProbeMQTT struct {
	Notifier string `yaml:"notifier"`        // an mqtt notifier of this manifest
	Topic    string `yaml:"topic,omitempty"` // the topic prefix, "{host}" being the host's name; default rootiest/hosts/{host}
}

// NetProbe defaults.
const (
	DefaultNetProbeEvery = time.Minute
	DefaultNetProbeTopic = "rootiest/hosts/{host}"
	NetProbeGateway      = "gateway"
)

// DefaultNetProbeAnchors and DefaultNetProbeIPSources are used when the manifest lists none.
var (
	DefaultNetProbeAnchors   = []string{"1.1.1.1:443", "8.8.8.8:443", NetProbeGateway}
	DefaultNetProbeIPSources = []string{"https://1.1.1.1/cdn-cgi/trace", "https://1.0.0.1/cdn-cgi/trace"}
)

// Runs says whether host runs the probe.
func (p *NetProbe) Runs(host string) bool {
	if p == nil {
		return false
	}
	for _, h := range p.Hosts {
		if h == host {
			return true
		}
	}
	return false
}

// Interval is how often the probe measures.
func (p NetProbe) Interval() time.Duration {
	if d, err := time.ParseDuration(p.Every); err == nil && d > 0 {
		return d
	}
	return DefaultNetProbeEvery
}

// AnchorList is the anchors, or the defaults.
func (p NetProbe) AnchorList() []string {
	if len(p.Anchors) > 0 {
		return p.Anchors
	}
	return DefaultNetProbeAnchors
}

// IPSourceList is the public-IP sources, or the defaults.
func (p NetProbe) IPSourceList() []string {
	if len(p.IPSources) > 0 {
		return p.IPSources
	}
	return DefaultNetProbeIPSources
}

// TopicFor is the topic prefix of host: <prefix>/status is its presence, <prefix>/net its last measurement.
func (q NetProbeMQTT) TopicFor(host string) string {
	t := q.Topic
	if t == "" {
		t = DefaultNetProbeTopic
	}
	return strings.ReplaceAll(t, "{host}", host)
}

func (m *Manifest) validateNetProbe(add func(string, string, ...any)) {
	p := m.NetProbe
	if p == nil {
		return
	}
	if len(p.Hosts) == 0 {
		add("netprobe.hosts", "at least one host is required")
	}
	seen := map[string]bool{}
	for _, h := range p.Hosts {
		if _, ok := m.Hosts[h]; !ok {
			add("netprobe.hosts", "%q is not a host of this manifest", h)
		}
		if seen[h] {
			add("netprobe.hosts", "%q is listed twice", h)
		}
		seen[h] = true
	}
	if p.Every != "" {
		if d, err := time.ParseDuration(p.Every); err != nil || d < 30*time.Second || d > time.Hour {
			add("netprobe.every", "must be a duration between 30s and 1h, got %q", p.Every)
		}
	}
	seen = map[string]bool{}
	for _, a := range p.Anchors {
		if why := netProbeAnchor(a); why != "" {
			add("netprobe.anchors", "%q %s", a, why)
		}
		if seen[a] {
			add("netprobe.anchors", "%q is listed twice", a)
		}
		seen[a] = true
	}
	for _, s := range p.IPSources {
		if u, err := url.Parse(s); err != nil || u.Scheme != "https" || u.Host == "" {
			add("netprobe.ip_sources", "%q must be an https URL", s)
		}
	}
	if sp := p.Speed; sp != nil {
		if sp.Every != "" {
			if d, err := time.ParseDuration(sp.Every); err != nil || d < time.Hour || d > 7*24*time.Hour {
				add("netprobe.speed.every", "must be a duration between 1h and 168h, got %q", sp.Every)
			}
		}
		if sp.DownloadMB < 0 || sp.DownloadMB > 500 {
			add("netprobe.speed.download_mb", "must be between 1 and 500, got %d", sp.DownloadMB)
		}
		if sp.UploadMB < 0 || sp.UploadMB > 200 {
			add("netprobe.speed.upload_mb", "must be between 1 and 200, got %d", sp.UploadMB)
		}
		if sp.URL != "" {
			if u, err := url.Parse(sp.URL); err != nil || u.Scheme != "https" || u.Host == "" {
				add("netprobe.speed.url", "%q must be an https URL", sp.URL)
			}
		}
	}
	if q := p.MQTT; q != nil {
		n, ok := m.Notifiers[q.Notifier]
		switch {
		case q.Notifier == "":
			add("netprobe.mqtt.notifier", "is required: the mqtt notifier whose brokers and credentials the probe uses")
		case !ok:
			add("netprobe.mqtt.notifier", "unknown notifier %q", q.Notifier)
		case n.Kind != NotifierMQTT:
			add("netprobe.mqtt.notifier", "%q is a %s notifier, not mqtt", q.Notifier, n.Kind)
		}
		if t := q.TopicFor("host"); strings.ContainsAny(t, "+# ") || strings.HasPrefix(t, "/") || strings.HasSuffix(t, "/") || strings.HasPrefix(t, "$") {
			add("netprobe.mqtt.topic", "must be a plain topic prefix (no wildcards, spaces, leading $ or slashes at either end), got %q", q.Topic)
		}
		if n, ok := m.Notifiers[q.Notifier]; ok && q.TopicFor("host") == n.Topic {
			add("netprobe.mqtt.topic", "is the notifier's own topic %q", n.Topic)
		}
	}
}

// netProbeAnchor says why a is not an anchor, or "" if it is.
func netProbeAnchor(a string) string {
	if a == NetProbeGateway {
		return ""
	}
	if net.ParseIP(a) != nil {
		return ""
	}
	host, port, err := net.SplitHostPort(a)
	if err != nil || host == "" {
		return "must be an IP address (pinged), host:port (a timed TCP connect) or " + NetProbeGateway
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "has a bad port"
	}
	if strings.ContainsAny(host, " /") {
		return "has a bad host"
	}
	return ""
}
