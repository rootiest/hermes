// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// fakeEnv answers docker commands from a table keyed by their arguments joined with spaces, and GETs from a table keyed by URL.
type fakeEnv struct {
	docker map[string]string
	get    map[string]getResult
}

type getResult struct {
	body   string
	status int
	took   time.Duration
	err    error
}

func (f fakeEnv) env() Env {
	return Env{
		Docker: func(_ context.Context, args ...string) (string, error) {
			out, ok := f.docker[strings.Join(args, " ")]
			if !ok {
				return "", errors.New("no such container")
			}
			return out, nil
		},
		Get: func(_ context.Context, url string) ([]byte, int, time.Duration, error) {
			r, ok := f.get[url]
			if !ok {
				return nil, 0, 0, errors.New("connection refused")
			}
			return []byte(r.body), r.status, r.took, r.err
		},
	}
}

const (
	stateFmt = "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}"
	ipFmt    = "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}"
	z2mGrep  = `exec z2m sh -c grep -cE '"type":"(Router|EndDevice)"' /config/zigbee2mqtt/database.db`
	matterDB = "exec matter sh -c cat /data/[0-9]*.json"
)

func TestChecksZ2M(t *testing.T) {
	spec := []CheckSpec{{ID: "ma-zigbee", Kind: "z2m", Target: "z2m"}}
	ok := fakeEnv{
		docker: map[string]string{"inspect -f " + stateFmt + " z2m": "running healthy\n", "inspect -f " + ipFmt + " z2m": "172.30.33.5\n", z2mGrep: "7\n"},
		get:    map[string]getResult{"http://172.30.33.5:8099/": {status: 200, took: 12*time.Millisecond + 300*time.Microsecond}},
	}
	if got := RunChecks(context.Background(), spec, ok.env()); len(got) != 1 || got[0] != "ma-zigbee up 13ms 7 devices" {
		t.Errorf("healthy: %q (the time is rounded up)", got)
	}
	one := ok
	one.docker = map[string]string{"inspect -f " + stateFmt + " z2m": "running\n", "inspect -f " + ipFmt + " z2m": "172.30.33.5", z2mGrep: "1"}
	one.get = map[string]getResult{"http://172.30.33.5:8099/": {status: 200, took: 10 * time.Microsecond}}
	if got := RunChecks(context.Background(), spec, one.env()); got[0] != "ma-zigbee up 1ms 1 device" {
		t.Errorf("one device, under a millisecond: %q (at least 1ms, singular)", got)
	}
	for name, tc := range map[string]struct {
		docker map[string]string
		get    map[string]getResult
		want   string
	}{
		"missing":          {map[string]string{}, nil, "ma-zigbee down container z2m missing"},
		"unhealthy":        {map[string]string{"inspect -f " + stateFmt + " z2m": "running unhealthy"}, nil, "ma-zigbee down container unhealthy"},
		"stopped":          {map[string]string{"inspect -f " + stateFmt + " z2m": "exited "}, nil, "ma-zigbee down container exited"},
		"frontend refuses": {map[string]string{"inspect -f " + stateFmt + " z2m": "running", "inspect -f " + ipFmt + " z2m": "172.30.33.5"}, nil, "ma-zigbee down frontend not answering"},
		"frontend 500": {map[string]string{"inspect -f " + stateFmt + " z2m": "running", "inspect -f " + ipFmt + " z2m": "172.30.33.5"},
			map[string]getResult{"http://172.30.33.5:8099/": {status: 500}}, "ma-zigbee down frontend not answering"},
	} {
		if got := RunChecks(context.Background(), spec, fakeEnv{docker: tc.docker, get: tc.get}.env()); got[0] != tc.want {
			t.Errorf("%s: got %q, want %q", name, got[0], tc.want)
		}
	}
}

func TestChecksOTBR(t *testing.T) {
	spec := []CheckSpec{{ID: "ma-thread", Kind: "otbr", Target: "http://127.0.0.1:8081"}}
	run := func(r getResult) string {
		return RunChecks(context.Background(), spec, fakeEnv{get: map[string]getResult{"http://127.0.0.1:8081/node": r}}.env())[0]
	}
	if got := run(getResult{body: `{"state":"router","routerCount":5,"networkName":"ha-thread-80b9"}`, status: 200, took: 2 * time.Millisecond}); got != "ma-thread up 2ms router, 5 routers on ha-thread-80b9" {
		t.Errorf("router: %q", got)
	}
	if got := run(getResult{body: `{"state":"leader"}`, status: 200, took: time.Millisecond}); got != "ma-thread up 1ms leader, ? routers on ?" {
		t.Errorf("leader without details: %q", got)
	}
	if got := run(getResult{body: `{"state":"detached"}`, status: 200}); got != "ma-thread down border router is detached" {
		t.Errorf("detached: %q", got)
	}
	for _, r := range []getResult{{body: `not json`, status: 200}, {body: `{}`, status: 200}, {status: 503}, {err: errors.New("x")}} {
		if got := run(r); got != "ma-thread down border router API not answering" {
			t.Errorf("%+v: %q", r, got)
		}
	}
	if got := RunChecks(context.Background(), spec, fakeEnv{}.env())[0]; got != "ma-thread down border router API not answering" {
		t.Errorf("no answer at all: %q", got)
	}
}

func TestChecksMatter(t *testing.T) {
	spec := []CheckSpec{{ID: "ma-matter", Kind: "matter", Target: "matter:5580"}}
	base := map[string]string{"inspect -f " + stateFmt + " matter": "running healthy", matterDB: `{"nodes":{"1":{},"2":{}}}`}
	get := map[string]getResult{"http://127.0.0.1:5580/": {status: 200, took: 4 * time.Millisecond}}
	if got := RunChecks(context.Background(), spec, fakeEnv{docker: base, get: get}.env())[0]; got != "ma-matter up 4ms 2 nodes" {
		t.Errorf("two nodes: %q", got)
	}
	one := map[string]string{"inspect -f " + stateFmt + " matter": "running", matterDB: `{"nodes":{"1":{}}}`}
	if got := RunChecks(context.Background(), spec, fakeEnv{docker: one, get: get}.env())[0]; got != "ma-matter up 4ms 1 node" {
		t.Errorf("one node: %q", got)
	}
	unknown := map[string]string{"inspect -f " + stateFmt + " matter": "running", matterDB: ``}
	if got := RunChecks(context.Background(), spec, fakeEnv{docker: unknown, get: get}.env())[0]; got != "ma-matter up 4ms ? nodes" {
		t.Errorf("unreadable node list: %q", got)
	}
	if got := RunChecks(context.Background(), spec, fakeEnv{docker: base}.env())[0]; got != "ma-matter down server not answering on 5580" {
		t.Errorf("port closed: %q", got)
	}
	if got := RunChecks(context.Background(), spec, fakeEnv{}.env())[0]; got != "ma-matter down container matter missing" {
		t.Errorf("container missing: %q", got)
	}
}

// broker answers each connection with reply (nothing when reply is empty), after reading the client's CONNECT; it returns the address and what it read.
func broker(t *testing.T, reply []byte) (string, <-chan []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got := make(chan []byte, 4)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 64)
				n, _ := c.Read(buf)
				got <- buf[:n]
				if len(reply) == 0 {
					<-done // says nothing and keeps the connection open
				}
				c.Write(reply)
			}()
		}
	}()
	return ln.Addr().String(), got
}

func TestChecksMQTT(t *testing.T) {
	run := func(addr string) string {
		return RunChecks(context.Background(), []CheckSpec{{ID: "mqtt", Kind: "mqtt", Target: addr}}, fakeEnv{}.env())[0]
	}
	addr, got := broker(t, []byte{0x20, 2, 0, 0}) // accepted
	if r := run(addr); !strings.HasPrefix(r, "mqtt up ") || !strings.HasSuffix(r, "ms answers MQTT") {
		t.Errorf("a broker that accepts: %q", r)
	}
	if c := <-got; len(c) != 26 || c[0] != 0x10 || string(c[4:8]) != "MQTT" || c[8] != 4 || c[9] != 2 {
		t.Errorf("a plain MQTT 3.1.1 CONNECT, clean session, no credentials: %v", c)
	}
	refuse, _ := broker(t, []byte{0x20, 2, 0, 5}) // not authorised, which is what a broker with no anonymous access says to this check
	if r := run(refuse); !strings.HasPrefix(r, "mqtt up ") {
		t.Errorf("a broker that refuses a client without credentials is up: %q", r)
	}
	web, _ := broker(t, []byte("HTTP/1.1 400 Bad Request\r\n"))
	if r := run(web); r != "mqtt down not an MQTT broker" {
		t.Errorf("something else on the port: %q", r)
	}
	old := mqttTimeout
	mqttTimeout = 150 * time.Millisecond
	t.Cleanup(func() { mqttTimeout = old })
	for name, reply := range map[string][]byte{"another packet type": {0x40, 2, 0, 0}, "a CONNACK of the wrong length": {0x20, 3, 0, 0}} {
		wrong, _ := broker(t, reply)
		if r := run(wrong); r != "mqtt down not an MQTT broker" {
			t.Errorf("%s: %q", name, r)
		}
	}
	mute, _ := broker(t, nil)
	if r := run(mute); r != "mqtt down broker did not answer a connect" {
		t.Errorf("accepts the connection and says nothing: %q", r)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := ln.Addr().String()
	ln.Close()
	if r := run(closed); r != "mqtt down not answering on "+closed {
		t.Errorf("nothing listening: %q", r)
	}
}

func TestChecksUnknownKindAndOrder(t *testing.T) {
	h := manifest.Host{Checks: map[string]manifest.Check{"b-check": {Kind: "ping", Target: "x"}, "a-check": {Kind: "ping", Target: "y"}}}
	got := RunChecks(context.Background(), ChecksFor(h), fakeEnv{}.env())
	if len(got) != 2 || got[0] != "a-check down unknown check kind ping" || got[1] != "b-check down unknown check kind ping" {
		t.Errorf("checks run in id order: %q", got)
	}
}

func TestChecksCache(t *testing.T) {
	if got := NewChecksCache(context.Background(), nil, Env{}, time.Hour).Lines(); got != nil {
		t.Errorf("no checks, no lines: %q", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := NewChecksCache(ctx, []CheckSpec{{ID: "x", Kind: "ping"}}, Env{}, time.Hour)
	deadline := time.Now().Add(time.Second)
	for len(c.Lines()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := c.Lines(); len(got) != 1 || got[0] != "x down unknown check kind ping" {
		t.Errorf("the first run populates the cache: %q", got)
	}
	c.mu.Lock()
	c.at = time.Now().Add(-6 * time.Minute)
	c.mu.Unlock()
	if got := c.Lines(); got != nil {
		t.Errorf("results older than five minutes are not served: %q", got)
	}
}

func TestChecksMatterWithoutDocker(t *testing.T) {
	spec := []CheckSpec{{ID: "ct-matter", Kind: "matter", Target: "core_matter_server:5580"}}
	get := map[string]getResult{"http://127.0.0.1:5580/": {status: 200, took: 3 * time.Millisecond}}
	env := fakeEnv{get: get}.env()
	env.Docker = nil
	env.MatterNodes = func(_ context.Context, port string) (int, error) {
		if port != "5580" {
			t.Errorf("port %q", port)
		}
		return 1, nil
	}
	if got := RunChecks(context.Background(), spec, env)[0]; got != "ct-matter up 3ms 1 node" {
		t.Errorf("one node: %q", got)
	}
	env.MatterNodes = func(context.Context, string) (int, error) { return 0, errors.New("refused") }
	if got := RunChecks(context.Background(), spec, env)[0]; got != "ct-matter up 3ms ? nodes" {
		t.Errorf("API not answering: %q", got)
	}
	env = fakeEnv{}.env()
	env.Docker = nil
	if got := RunChecks(context.Background(), spec, env)[0]; got != "ct-matter down server not answering on 5580" {
		t.Errorf("port closed: %q", got)
	}
}

func TestDefaultEnvDockerTimesOut(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "docker")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := dockerCheckTimeout
	dockerCheckTimeout = 100 * time.Millisecond
	t.Cleanup(func() { dockerCheckTimeout = old })

	done := make(chan error, 1)
	go func() {
		_, err := DefaultEnv(t.TempDir()).Docker(context.Background(), "exec", "z2m", "true")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected timeout error, got nil")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("DefaultEnv().Docker hung without a timeout")
	}
}

func TestChecksCacheRunsFirstPassInBackground(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	unblock := make(chan struct{})
	env := Env{
		Docker: func(ctx context.Context, args ...string) (string, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-unblock:
				return "", errors.New("missing")
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	}
	made := make(chan *ChecksCache, 1)
	go func() {
		made <- NewChecksCache(ctx, []CheckSpec{{ID: "z", Kind: "z2m", Target: "z2m"}}, env, time.Hour)
	}()
	var c *ChecksCache
	select {
	case c = <-made:
	case <-time.After(500 * time.Millisecond):
		close(unblock)
		t.Fatal("NewChecksCache blocked on the first check run")
	}
	<-started
	if got := c.Lines(); got != nil {
		t.Fatalf("before first run finishes: got %q, want nil", got)
	}
	close(unblock)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if got := c.Lines(); len(got) == 1 && got[0] == "z down container z2m missing" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("first run did not populate cache: %q", c.Lines())
}
