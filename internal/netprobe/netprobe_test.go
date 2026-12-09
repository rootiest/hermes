// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package netprobe

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMeasureAnchorsIPAndBootTime(t *testing.T) {
	trace := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "fl=1\nh=1.1.1.1\nip=203.0.113.9\nts=1\n")
	}))
	defer trace.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer down.Close()
	var tries atomic.Int32
	p := &Prober{
		Host: "h", Version: "v1", Anchors: []string{"1.1.1.1:443", "10.0.0.9:443", "9.9.9.9", Gateway}, IPSources: []string{down.URL, trace.URL},
		Samples: 4, Gap: time.Millisecond,
		DialTCP: func(ctx context.Context, addr string) error {
			if addr == "10.0.0.9:443" && tries.Add(1)%2 == 0 {
				return errors.New("i/o timeout")
			}
			return nil
		},
		Ping:     func(ctx context.Context, ip net.IP, seq int) error { return errNotPermitted },
		Gateway:  func() (net.IP, error) { return nil, errors.New("no IPv4 default gateway") },
		BootTime: func() (time.Time, error) { return time.Unix(1000, 0), nil },
		Now:      func() time.Time { return time.Unix(2000, 0) },
	}
	r := p.Measure(context.Background())
	if r.PublicIP != "203.0.113.9" || r.PublicIPError != "" {
		t.Errorf("public ip %q (%s): the second source answers", r.PublicIP, r.PublicIPError)
	}
	if !r.BootTime.Equal(time.Unix(1000, 0)) || !r.Time.Equal(time.Unix(2000, 0)) || r.Host != "h" || r.Version != "v1" {
		t.Errorf("result %+v", r)
	}
	ok, half, ping, gw := r.Anchors[0], r.Anchors[1], r.Anchors[2], r.Anchors[3]
	if ok.Method != MethodTCP || ok.Sent != 4 || ok.Received != 4 || ok.Loss != 0 || ok.RTTms == nil || ok.Error != "" {
		t.Errorf("answering anchor %+v", ok)
	}
	if half.Sent != 4 || half.Received != 2 || half.Loss != 0.5 || half.Error == "" {
		t.Errorf("half-lost anchor %+v", half)
	}
	if ping.Method != MethodICMP || ping.Sent != 0 || ping.Loss != 0 || !strings.Contains(ping.Error, "ping_group_range") {
		t.Errorf("a ping that may not be sent is not a loss: %+v", ping)
	}
	if gw.Method != MethodICMP || gw.Sent != 0 || gw.Error != "no IPv4 default gateway" {
		t.Errorf("gateway %+v", gw)
	}
}

func TestPublicIPErrorsNameEachSource(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ip=not-an-ip\n") }))
	defer bad.Close()
	none := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "h=x\n") }))
	defer none.Close()
	_, err := (&Prober{IPSources: []string{bad.URL, none.URL}}).publicIP(context.Background())
	if err == nil || !strings.Contains(err.Error(), "is not an IP address") || !strings.Contains(err.Error(), "no ip= line") {
		t.Errorf("err %v", err)
	}
}

func TestMedianRTT(t *testing.T) {
	a := finish(Anchor{Sent: 4, Received: 4}, []float64{4, 1, 3, 2})
	if a.RTTms == nil || *a.RTTms != 2.5 {
		t.Errorf("median of four: %v", a.RTTms)
	}
	a = finish(Anchor{Sent: 3, Received: 0}, nil)
	if a.RTTms != nil || a.Loss != 1 {
		t.Errorf("nothing answered: %+v", a)
	}
}

func TestDialTCPCountsARefusalAsAnAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens there now: the kernel refuses
	if err := (&Prober{}).dialTCP(context.Background(), addr); err != nil {
		t.Errorf("a refused connect reached the far end: %v", err)
	}
}

func TestBootTimeAndGatewayFiles(t *testing.T) {
	dir := t.TempDir()
	stat := filepath.Join(dir, "stat")
	os.WriteFile(stat, []byte("cpu  1 2 3\nbtime 1765000000\nprocesses 9\n"), 0o644)
	if bt, err := BootTime(stat); err != nil || bt.Unix() != 1765000000 {
		t.Errorf("btime %v %v", bt, err)
	}
	route := filepath.Join(dir, "route")
	os.WriteFile(route, []byte(strings.Join([]string{
		"Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT",
		"wlan0\t00000000\t0156A8C0\t0003\t0\t0\t600\t00000000\t0\t0\t0",
		"eth0\t00000000\t0156A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0",
		"eth0\t0056A8C0\t00000000\t0001\t0\t0\t100\t00FFFFFF\t0\t0\t0",
	}, "\n")), 0o644)
	if gw, err := DefaultGateway(route); err != nil || gw.String() != "192.168.86.1" {
		t.Errorf("gateway %v %v", gw, err)
	}
	os.WriteFile(route, []byte("Iface\tDestination\n"), 0o644)
	if _, err := DefaultGateway(route); err == nil {
		t.Error("no default route")
	}
}

func TestChecksum(t *testing.T) {
	msg := []byte{8, 0, 0, 0, 0, 1, 0, 1}
	c := checksum(msg)
	msg[2], msg[3] = byte(c>>8), byte(c)
	if checksum(msg) != 0 {
		t.Error("a message with its checksum must sum to zero")
	}
}

func TestSpeedTest(t *testing.T) {
	var gotUp atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/__down":
			n, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
			w.Write(make([]byte, n))
		case "/__up":
			n, _ := io.Copy(io.Discard, r.Body)
			gotUp.Store(n)
		}
	}))
	defer srv.Close()
	s := (&SpeedTester{Base: srv.URL + "/", DownBytes: 1 << 20, UpBytes: 300 << 10}).Run(context.Background())
	if s.Error != "" || s.DownMbps == nil || s.UpMbps == nil || s.UpBytes != 300<<10 || gotUp.Load() != 300<<10 {
		t.Errorf("speed %+v (server got %d)", s, gotUp.Load())
	}
	if s.DownBytes <= 0 || s.DownBytes > 1<<20 {
		t.Errorf("down bytes %d: the first chunk starts the clock and is not counted", s.DownBytes)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }))
	defer failing.Close()
	s = (&SpeedTester{Base: failing.URL, DownBytes: 10, UpBytes: 10}).Run(context.Background())
	if !strings.Contains(s.Error, "download: HTTP 429") || !strings.Contains(s.Error, "upload: HTTP 429") || s.DownMbps != nil {
		t.Errorf("failing speed test %+v", s)
	}
}

func TestLoopNeverMeasuresDuringASpeedTest(t *testing.T) {
	var inSpeed, overlap, measures atomic.Int32
	speed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(60 * time.Millisecond)
		w.Write([]byte("xx"))
	}))
	defer speed.Close()
	// a speed test lasts, as the loop sees it, from sending a request to closing its body: marked on the client's side, since the server's handler
	// can still be returning after the client has read the body and the loop has moved on
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		inSpeed.Add(1)
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			inSpeed.Add(-1)
			return nil, err
		}
		resp.Body = &onClose{ReadCloser: resp.Body, done: func() { inSpeed.Add(-1) }}
		return resp, nil
	})}
	p := &Prober{Anchors: []string{"a:1"}, Samples: 1, IPSources: []string{"http://127.0.0.1:1/"},
		DialTCP: func(ctx context.Context, addr string) error {
			measures.Add(1)
			if inSpeed.Load() > 0 {
				overlap.Add(1)
			}
			return nil
		},
		BootTime: func() (time.Time, error) { return time.Time{}, errors.New("none") }}
	var published atomic.Int32
	l := &Loop{Prober: p, Every: 20 * time.Millisecond, First: time.Millisecond, Speed: &SpeedTester{Base: speed.URL, DownBytes: 2, UpBytes: 2, HTTP: client},
		SpeedEvery: 100 * time.Millisecond, Publish: func(b []byte) { published.Add(1) }}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	l.Run(ctx)
	if overlap.Load() != 0 {
		t.Errorf("%d measurements ran during a speed test", overlap.Load())
	}
	if measures.Load() < 3 || published.Load() < 3 {
		t.Errorf("only %d measurements, %d published", measures.Load(), published.Load())
	}
	if r := l.Latest(); r == nil || r.Speed == nil {
		t.Errorf("the last measurement carries the last speed test: %+v", r)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// onClose calls done once, when the body is first closed.
type onClose struct {
	io.ReadCloser
	once sync.Once
	done func()
}

func (b *onClose) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.done)
	return err
}
