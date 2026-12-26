// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// signedReadsManifest has the host h2, at the test's own address, copy svc from h1, and h1 take group g back from it.
const signedReadsManifest = `version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: worker, edge: true, require_signed_reads: SWITCH}
  h2: {tailnet: 100.64.0.2, role: witness, edge: true, promoted_marker: docker/standby/PROMOTED, keys: ["KEY"]}
failover_groups:
  g: {home: h1, backups: [h2], receive: {}}
services:
  svc:
    compose: docker/svc
    home: h1
    fallbacks: [h2]
    failover: g
    data: [{path: docker/svc/s.db, kind: sqlite}]
    replica: {mode: on, install: true, schedule: "every 5m"}
`

// signedReadsHost makes a home with a host key and the manifest that lists it for h2.
func signedReadsHost(t *testing.T, require string) (home, manifestYAML string, k *hostkey.Key) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	k, err := hostkey.Generate(defaultHostKey())
	if err != nil {
		t.Fatal(err)
	}
	return home, strings.NewReplacer("SWITCH", require, "KEY", k.Public()).Replace(signedReadsManifest), k
}

func TestTheDaemonFollowsTheSwitchForSignedReads(t *testing.T) {
	for require, refused := range map[string]bool{"true": true, "false": false} {
		t.Run(require, func(t *testing.T) {
			_, y, k := signedReadsHost(t, require)
			dir := t.TempDir()
			mf := filepath.Join(dir, "m.yaml")
			// without the group: its fences would look at the Docker of the machine the test runs on
			y = strings.NewReplacer("failover_groups:\n  g: {home: h1, backups: [h2], receive: {}}\n", "", "    failover: g\n", "").Replace(y) +
				"access: {tag: tag:hermes, owner: me@example.com}\n"
			if err := os.WriteFile(mf, []byte(y), 0o600); err != nil {
				t.Fatal(err)
			}
			tsSock := fakeTailscaleSocket(t, `{"Node":{"Name":"h2.tailnet.ts.net.","ComputedName":"h2","Tags":["tag:hermes"],"Addresses":["100.64.0.2/32"]},"UserProfile":{"LoginName":"tagged-devices"}}`)
			ctx, cancel := context.WithCancel(context.Background())
			ready, done := make(chan string, 1), make(chan error, 1)
			go func() {
				done <- runDaemon(ctx, runOptions{manifest: mf, host: "h1", docker: filepath.Join(dir, "none.sock"), listen: "127.0.0.1:0", tsSocket: tsSock, interval: time.Hour}, ready)
			}()
			defer func() { cancel(); <-done }()
			var addr string
			select {
			case addr = <-ready:
			case err := <-done:
				done <- err
				t.Fatalf("daemon exited early: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("daemon did not start listening")
			}
			get := func(sign bool) int {
				req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/replica/svc", nil)
				if sign {
					if err := hostSigner(k, "h2")(req, nil, "h1"); err != nil {
						t.Fatal(err)
					}
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				return resp.StatusCode
			}
			// a read that is let through gets the index, or 503 until there is one
			if got := get(false); (got == http.StatusUnauthorized) != refused || got == http.StatusForbidden {
				t.Errorf("unsigned: %d", got)
			}
			if got := get(true); got != http.StatusOK && got != http.StatusServiceUnavailable {
				t.Errorf("signed: %d", got)
			}
		})
	}
}

// ownerTransport stands in for the owner's API: it notes which requests carried a signature and answers every read with 503.
type ownerTransport struct {
	mu   sync.Mutex
	seen map[string]string // method and path -> the signature header
}

func (o *ownerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.seen[r.Method+" "+r.URL.Path] = r.Header.Get(hostkey.Header)
	code := http.StatusServiceUnavailable
	if r.Method == http.MethodPost {
		code = http.StatusOK
	}
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
}

func (o *ownerTransport) sig(what string) (string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s, ok := o.seen[what]
	return s, ok
}

func TestEveryReaderOfAReplicaSignsWithTheHostsKey(t *testing.T) {
	home, y, k := signedReadsHost(t, "true")
	m, err := manifest.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	old, docker := http.DefaultTransport, standbyDocker
	defer func() { http.DefaultTransport, standbyDocker = old, docker }()
	standbyDocker = func() dockeract.API { return &dockeract.Fake{} } // an install looks for a copy that runs here
	const read = "GET /v1/replica/svc"

	// the daemon's schedule
	o := &ownerTransport{seen: map[string]string{}}
	http.DefaultTransport = o
	_, _, closeFallback := startReplicaFallback(t.Context(), m, "h2", home)
	waitFor(t, func() bool { _, ok := o.sig(read); return ok })
	closeFallback()
	if s, _ := o.sig(read); !strings.HasPrefix(s, "host=h2;") {
		t.Errorf("the schedule's read: %q", s)
	}

	// a move's last copy
	o = &ownerTransport{seen: map[string]string{}}
	http.DefaultTransport = o
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := lastCopy(m, "g", "h2", home, db, hostSigner(k, "h2"))(t.Context(), "svc"); err == nil {
		t.Error("the owner has no generation to give")
	}
	if s, ok := o.sig(read); !strings.HasPrefix(s, "host=h2;") {
		t.Errorf("the move's read: %v %q", ok, s)
	}

	// a failback's receive
	r, closeReceiver := startReceiver(t.Context(), m, "h1", home)
	defer closeReceiver()
	if r == nil || r.sign == nil {
		t.Errorf("the receiver has no signer: %+v", r)
	}
}
