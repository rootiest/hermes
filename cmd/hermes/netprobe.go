// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/netprobe"
)

// newProber is the prober the manifest describes for host self.
func newProber(p *manifest.NetProbe, self string) *netprobe.Prober {
	return &netprobe.Prober{Host: self, Version: version, Anchors: p.AnchorList(), IPSources: p.IPSourceList()}
}

// newSpeedTester is the speed test the manifest describes, nil when it has none.
func newSpeedTester(p *manifest.NetProbe) *netprobe.SpeedTester {
	if p.Speed == nil {
		return nil
	}
	down, up := p.Speed.Sizes()
	return &netprobe.SpeedTester{Base: p.Speed.Endpoint(), DownBytes: down, UpBytes: up}
}

// startNetProbe starts the connectivity probe on a host the manifest lists for it (docs/netprobe.md): the measurement loop and, with mqtt, the presence
// publisher. It returns the last measurement as JSON for the heartbeat pages (nil when the host does not run the probe) and what stops it. Without the
// MQTT password the probe still measures and serves; that is logged.
func startNetProbe(ctx context.Context, m *manifest.Manifest, self, home string) (func() []byte, func()) {
	p := m.NetProbe
	if !p.Runs(self) {
		return nil, func() {}
	}
	nctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	loop := &netprobe.Loop{Prober: newProber(p, self), Every: p.Interval(), Speed: newSpeedTester(p), Logf: log.Printf}
	if p.Speed != nil {
		loop.SpeedEvery = p.Speed.Interval()
	}
	if pub := newPublisher(m, self, home); pub != nil {
		loop.Publish = pub.Update
		wg.Add(1)
		go func() { defer wg.Done(); pub.Run(nctx) }()
	}
	wg.Add(1)
	go func() { defer wg.Done(); loop.Run(nctx) }()
	speed := "no speed test"
	if p.Speed != nil {
		speed = "a speed test every " + p.Speed.Interval().String()
	}
	log.Printf("hermes: netprobe: every %s to %s, %s", p.Interval(), strings.Join(p.AnchorList(), ", "), speed)
	return loop.LatestJSON, func() { cancel(); wg.Wait() }
}

// newPublisher is the presence publisher for self, nil when the probe has no mqtt block or the notifier's password is not in this host's secrets.
func newPublisher(m *manifest.Manifest, self, home string) *netprobe.Publisher {
	q := m.NetProbe.MQTT
	if q == nil {
		return nil
	}
	n := m.Notifiers[q.Notifier]
	secrets, err := loadHostSecrets("", m.Hosts[self], home)
	if err != nil {
		log.Printf("hermes: netprobe: not publishing to MQTT: %v", err)
		return nil
	}
	pw := ""
	if secrets != nil {
		pw = secrets.Notifiers[n.Secret]
	}
	if n.Secret != "" && pw == "" {
		log.Printf("hermes: netprobe: not publishing to MQTT: the secret %q (notifier %s) is not in this host's notify secrets", n.Secret, q.Notifier)
		return nil
	}
	return &netprobe.Publisher{
		Endpoints: n.Endpoints, User: n.MQTTUser(self), Password: pw, ClientID: "hermes-" + self + "-net", Prefix: q.TopicFor(self),
		Logf: log.Printf, Redact: secrets.Redact,
	}
}

// runProbeNet is `hermes probe net`: one measurement now, as the daemon would take it, without publishing. --speed runs the speed test too.
func runProbeNet(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("probe net", flag.ContinueOnError)
	fs.SetOutput(stderr)
	manifestPath := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	host := fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
	asJSON := fs.Bool("json", false, "print the measurement as JSON, as /net.json serves it")
	speed := fs.Bool("speed", false, "run the speed test too (the manifest's sizes, or the defaults)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// the manifest is optional here: without one (the workstation) the defaults are measured
	np, self := &manifest.NetProbe{}, *host
	if path := cmp.Or(*manifestPath, defaultManifestPath()); path != "" {
		m, err := loadManifest(path)
		if err == nil {
			err = m.Validate()
		}
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %s: %v\n", path, err)
			return 2
		}
		if m.NetProbe != nil {
			np = m.NetProbe
		}
		if self == "" {
			self = catalog.Self(m)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	r := newProber(np, self).Measure(ctx)
	if *speed {
		st := newSpeedTester(np)
		if st == nil {
			down, up := manifest.NetProbeSpeed{}.Sizes()
			st = &netprobe.SpeedTester{DownBytes: down, UpBytes: up}
		}
		sp := st.Run(ctx)
		r.Speed = &sp
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(r)
		return 0
	}
	printNet(stdout, r)
	return 0
}

func printNet(w io.Writer, r netprobe.Result) {
	ip := r.PublicIP
	if ip == "" {
		ip = "unknown (" + r.PublicIPError + ")"
	}
	fmt.Fprintf(w, "public ip  %s\n", ip)
	if !r.BootTime.IsZero() {
		fmt.Fprintf(w, "booted     %s\n", r.BootTime.Local().Format(time.DateTime))
	}
	for _, a := range r.Anchors {
		name := a.Name
		if a.Target != "" {
			name += " (" + a.Target + ")"
		}
		rtt := "-"
		if a.RTTms != nil {
			rtt = fmt.Sprintf("%.1f ms", *a.RTTms)
		}
		line := fmt.Sprintf("%-26s %-4s %9s  %d/%d answered", name, a.Method, rtt, a.Received, a.Sent)
		if a.Error != "" {
			line += "  " + a.Error
		}
		fmt.Fprintln(w, line)
	}
	if s := r.Speed; s != nil {
		f := func(v *float64) string {
			if v == nil {
				return "-"
			}
			return fmt.Sprintf("%.1f Mbit/s", *v)
		}
		fmt.Fprintf(w, "speed      down %s, up %s", f(s.DownMbps), f(s.UpMbps))
		if s.Error != "" {
			fmt.Fprintf(w, "  (%s)", s.Error)
		}
		fmt.Fprintln(w)
	}
}
