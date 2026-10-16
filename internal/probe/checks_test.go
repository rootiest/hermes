// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"errors"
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
	if got := c.Lines(); len(got) != 1 || got[0] != "x down unknown check kind ping" {
		t.Errorf("the first run is synchronous: %q", got)
	}
	c.mu.Lock()
	c.at = time.Now().Add(-6 * time.Minute)
	c.mu.Unlock()
	if got := c.Lines(); got != nil {
		t.Errorf("results older than five minutes are not served: %q", got)
	}
}
