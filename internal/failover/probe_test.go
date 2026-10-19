// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestThePoolAsTheWatchersReadIt(t *testing.T) {
	answer, status := "", http.StatusOK
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.WriteHeader(status)
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	p := &Probes{Account: "acct", Pool: "pool1", APIBase: srv.URL, Token: func() (string, error) { return "tok", nil }}
	for body, want := range map[string]Pool{
		`{"success": true, "result": {"enabled": true, "healthy": true}}`:   PoolHealthy,
		`{"success": true, "result": {"enabled": true, "healthy": false}}`:  PoolUnhealthy,
		`{"success": true, "result": {"enabled": false, "healthy": false}}`: PoolDisabled,
		`{"success": true, "result": {"enabled": true}}`:                    PoolHealthy, // "true null" is not "true false" in watch-*.sh
		`{"success": false, "errors": [{"message": "auth"}]}`:               PoolUnknown,
		`{"success": true, "result": {}}`:                                   PoolUnknown,
		`not json`:                                                          PoolUnknown,
	} {
		answer = body
		if got := p.pool(context.Background()); got != want {
			t.Errorf("%s: %v, want %v", body, got, want)
		}
	}
	if gotAuth != "Bearer tok" || gotPath != "/accounts/acct/load_balancers/pools/pool1" {
		t.Errorf("request: %q %q", gotAuth, gotPath)
	}
	p.Token = func() (string, error) { return "", errors.New("no token file") }
	if got := p.pool(context.Background()); got != PoolUnknown {
		t.Errorf("no token: %v", got)
	}
}

func TestHTTPAnyAnswerIsAlive(t *testing.T) {
	code := http.StatusBadGateway
	var host string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { host = r.Host; w.WriteHeader(code) }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	p := &Probes{URL: "https://example.com/", Public: "127.0.0.1", HTTPTimeout: 2 * time.Second}
	// the test server's certificate is not for example.com: a TLS failure is no answer, as curl without -k
	if got := p.httpOn(context.Background(), port); got != Down {
		t.Errorf("a bad certificate: %v", got)
	}
	p.insecure = true
	for _, c := range []int{http.StatusOK, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusFound} {
		code = c
		if got := p.httpOn(context.Background(), port); got != Up {
			t.Errorf("%d: %v, want up (an answer is alive)", c, got)
		}
	}
	if host != "example.com" {
		t.Errorf("the name is kept: Host %q", host)
	}
	srv.Close()
	if got := p.httpOn(context.Background(), port); got != Down {
		t.Errorf("nothing listening: %v", got)
	}
}

func TestObserveMakesTheThreeChecks(t *testing.T) {
	p := &Probes{URL: "https://example.invalid/", Public: "192.0.2.1", HTTPTimeout: 100 * time.Millisecond, Tailnet: "100.64.0.1",
		Ping: func(_ context.Context, a string) error {
			return map[bool]error{true: nil, false: errors.New("x")}[a == "100.64.0.1"]
		},
		Token: func() (string, error) { return "", errors.New("none") }}
	o := p.Observe(context.Background())
	if o.HTTP != Down || o.Tailscale != Up || o.Pool != PoolUnknown || o.String() != "http=down tailscale=up pool=unknown" {
		t.Errorf("%+v %s", o, o)
	}
}

func TestTheSecondOpinion(t *testing.T) {
	answers := map[string]any{}
	var asked atomic.Int32
	p := &Probes{URL: "https://example.invalid/", Public: "192.0.2.1", HTTPTimeout: 50 * time.Millisecond, Tailnet: "100.64.0.1",
		Ping:      func(context.Context, string) error { return errors.New("no reply") },
		Token:     func() (string, error) { return "", errors.New("none") },
		Witnesses: []string{"iolaus", "hestia", "prometheus"},
		AskWitness: func(_ context.Context, w string) (bool, error) {
			asked.Add(1)
			if err, ok := answers[w].(error); ok {
				return false, err
			}
			return answers[w] == true, nil
		}}
	ctx := context.Background()
	answers = map[string]any{"hestia": true, "iolaus": false, "prometheus": errors.New("timeout")}
	if o := p.Observe(ctx); o.Tailscale != Up || o.String() != "http=down tailscale=up pool=unknown (second opinion: hestia reaches it)" {
		t.Errorf("a witness reaches it: %s", o)
	}
	answers = map[string]any{"hestia": false, "iolaus": false, "prometheus": errors.New("timeout")}
	if o := p.Observe(ctx); o.Tailscale != Down || o.Opinion != "hestia,iolaus do not reach it; prometheus did not answer" {
		t.Errorf("none does: %s", o)
	}
	asked.Store(0)
	p.Ping = func(context.Context, string) error { return nil }
	if o := p.Observe(ctx); o.Tailscale != Up || o.Opinion != "" || asked.Load() != 0 {
		t.Errorf("its own ping works: nobody is asked: %s, %d asked", o, asked.Load())
	}
}
