// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package netprobe is the connectivity probe of docs/netprobe.md (hermes #335): a host's public IP, how well it reaches a few anchors, and its boot time, so
// that a gap in the record can be read afterwards (the same boot time: the network dropped while the host stayed up; a new one: it restarted).
package netprobe

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Result is one measurement, as served at /net.json and published to <prefix>/net.
type Result struct {
	Host          string    `json:"host"`
	Time          time.Time `json:"ts"`
	PublicIP      string    `json:"public_ip,omitempty"`
	PublicIPError string    `json:"public_ip_error,omitempty"` // why no source answered; empty when PublicIP is set
	BootTime      time.Time `json:"boot_time,omitzero"`
	Anchors       []Anchor  `json:"anchors"`
	Speed         *Speed    `json:"speed,omitempty"` // the last speed test, which runs far less often than the rest (its own ts)
	Version       string    `json:"hermes,omitempty"`
}

// Anchor is what one anchor answered.
type Anchor struct {
	Name     string   `json:"name"`             // as the manifest lists it
	Target   string   `json:"target,omitempty"` // the address measured, when it is not the name (the gateway)
	Method   string   `json:"method"`           // tcp or icmp
	Sent     int      `json:"sent"`
	Received int      `json:"received"`
	Loss     float64  `json:"loss"`             // the share of attempts that got no answer, 0 to 1
	RTTms    *float64 `json:"rtt_ms,omitempty"` // the median of the answers, to a tenth of a millisecond
	Error    string   `json:"error,omitempty"`  // the last failure, or why the anchor could not be measured at all
}

// Methods.
const (
	MethodTCP  = "tcp"
	MethodICMP = "icmp"
)

// Gateway is the anchor name that stands for the host's default gateway.
const Gateway = "gateway"

// Prober measures. The zero value of each hook uses the real thing.
type Prober struct {
	Host      string
	Version   string
	Anchors   []string
	IPSources []string
	Samples   int           // attempts per anchor, default 3
	Timeout   time.Duration // per attempt, default 2s
	Gap       time.Duration // between attempts at one anchor, default 200ms

	HTTP     *http.Client
	DialTCP  func(ctx context.Context, addr string) error        // a TCP connect, closed again at once
	Ping     func(ctx context.Context, ip net.IP, seq int) error // one ICMP echo, answered or not
	Gateway  func() (net.IP, error)
	BootTime func() (time.Time, error)
	Now      func() time.Time
}

func (p *Prober) samples() int {
	if p.Samples > 0 {
		return p.Samples
	}
	return 3
}

func (p *Prober) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return 2 * time.Second
}

func (p *Prober) gap() time.Duration {
	if p.Gap > 0 {
		return p.Gap
	}
	return 200 * time.Millisecond
}

func (p *Prober) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Measure takes one measurement: the anchors at the same time, and the public IP beside them.
func (p *Prober) Measure(ctx context.Context) Result {
	r := Result{Host: p.Host, Version: p.Version, Time: p.now().UTC()}
	boot := p.BootTime
	if boot == nil {
		boot = func() (time.Time, error) { return BootTime("/proc/stat") }
	}
	if t, err := boot(); err == nil {
		r.BootTime = t.UTC()
	}
	var wg sync.WaitGroup
	r.Anchors = make([]Anchor, len(p.Anchors))
	for i, a := range p.Anchors {
		wg.Add(1)
		go func() { defer wg.Done(); r.Anchors[i] = p.anchor(ctx, a) }()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		ip, err := p.publicIP(ctx)
		if err != nil {
			r.PublicIPError = err.Error()
		}
		r.PublicIP = ip
	}()
	wg.Wait()
	return r
}

// anchor measures one anchor: Samples attempts, Gap apart.
func (p *Prober) anchor(ctx context.Context, name string) Anchor {
	a := Anchor{Name: name}
	var try func(ctx context.Context, seq int) error
	switch ip := net.ParseIP(name); {
	case name == Gateway:
		a.Method = MethodICMP
		gw := p.Gateway
		if gw == nil {
			gw = func() (net.IP, error) { return DefaultGateway("/proc/net/route") }
		}
		g, err := gw()
		if err != nil {
			a.Error = err.Error()
			return a
		}
		a.Target = g.String()
		try = func(ctx context.Context, seq int) error { return p.ping(ctx, g, seq) }
	case ip != nil:
		a.Method = MethodICMP
		try = func(ctx context.Context, seq int) error { return p.ping(ctx, ip, seq) }
	default:
		a.Method = MethodTCP
		try = func(ctx context.Context, _ int) error { return p.dialTCP(ctx, name) }
	}
	var rtts []float64
	for i := range p.samples() {
		if i > 0 {
			select {
			case <-ctx.Done():
				a.Error = ctx.Err().Error()
				return finish(a, rtts)
			case <-time.After(p.gap()):
			}
		}
		actx, cancel := context.WithTimeout(ctx, p.timeout())
		start := time.Now()
		err := try(actx, i+1)
		took := time.Since(start)
		cancel()
		a.Sent++
		if err != nil {
			a.Error = err.Error()
			if errors.Is(err, errNotPermitted) {
				a.Sent = 0 // nothing was sent: not a loss
				return finish(a, rtts)
			}
			continue
		}
		a.Received++
		rtts = append(rtts, float64(took.Microseconds())/1000)
	}
	if a.Received == a.Sent {
		a.Error = "" // every attempt answered
	}
	return finish(a, rtts)
}

func finish(a Anchor, rtts []float64) Anchor {
	if a.Sent > 0 {
		a.Loss = math.Round(float64(a.Sent-a.Received)/float64(a.Sent)*100) / 100
	}
	if len(rtts) > 0 {
		slices.Sort(rtts)
		m := rtts[len(rtts)/2]
		if len(rtts)%2 == 0 {
			m = (rtts[len(rtts)/2-1] + m) / 2
		}
		m = math.Round(m*10) / 10
		a.RTTms = &m
	}
	return a
}

// dialTCP times a TCP connect. A refused connection is an answer too: the far end is reachable, and that is what is measured.
func (p *Prober) dialTCP(ctx context.Context, addr string) error {
	if p.DialTCP != nil {
		return p.DialTCP(ctx, addr)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return nil
		}
		return err
	}
	return c.Close()
}

func (p *Prober) ping(ctx context.Context, ip net.IP, seq int) error {
	if p.Ping != nil {
		return p.Ping(ctx, ip, seq)
	}
	return Ping(ctx, ip, seq)
}

// publicIP asks each source in turn for the address the host's traffic leaves from.
func (p *Prober) publicIP(ctx context.Context) (string, error) {
	if len(p.IPSources) == 0 {
		return "", errors.New("no public-IP source")
	}
	client := p.HTTP
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	var errs []string
	for _, src := range p.IPSources {
		ip, err := traceIP(ctx, client, src)
		if err == nil {
			return ip, nil
		}
		errs = append(errs, err.Error())
	}
	return "", errors.New(strings.Join(errs, "; "))
}

// traceIP reads the "ip=" line of a Cloudflare /cdn-cgi/trace answer.
func traceIP(ctx context.Context, client *http.Client, src string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return "", fmt.Errorf("%s: %w", src, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err // the URL is in the error already
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: HTTP %d", src, resp.StatusCode)
	}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 8<<10))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "ip="); ok {
			ip := net.ParseIP(strings.TrimSpace(v))
			if ip == nil {
				return "", fmt.Errorf("%s: %q is not an IP address", src, v)
			}
			return ip.String(), nil
		}
	}
	return "", fmt.Errorf("%s: no ip= line", src)
}

// BootTime reads the boot time (btime) from /proc/stat.
func BootTime(path string) (time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "btime "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, fmt.Errorf("%s: btime %q", path, v)
			}
			return time.Unix(n, 0), nil
		}
	}
	return time.Time{}, fmt.Errorf("%s: no btime line", path)
}

// DefaultGateway reads the IPv4 default route's gateway from /proc/net/route, the one with the lowest metric.
func DefaultGateway(path string) (net.IP, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var best net.IP
	bestMetric := math.MaxInt
	sc := bufio.NewScanner(f)
	sc.Scan() // the header
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < 8 || fs[1] != "00000000" || fs[7] != "00000000" {
			continue // not a default route
		}
		flags, err1 := strconv.ParseUint(fs[3], 16, 32)
		gw, err2 := strconv.ParseUint(fs[2], 16, 32)
		metric, err3 := strconv.Atoi(fs[6])
		if err1 != nil || err2 != nil || err3 != nil || flags&0x1 == 0 || flags&0x2 == 0 || gw == 0 {
			continue // down, or no gateway
		}
		if metric < bestMetric {
			// the kernel writes the address in host byte order: little-endian here
			best = net.IPv4(byte(gw), byte(gw>>8), byte(gw>>16), byte(gw>>24))
			bestMetric = metric
		}
	}
	if best == nil {
		return nil, errors.New("no IPv4 default gateway")
	}
	return best, nil
}
