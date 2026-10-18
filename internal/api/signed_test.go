// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func keyFor(t *testing.T) (*hostkey.Key, ed25519.PublicKey) {
	t.Helper()
	k, err := hostkey.Generate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := hostkey.ParsePublic(k.Public())
	return k, p
}

// signedServer is beta's API with keys listed for the hosts in keys.
func signedServer(t *testing.T, keys map[string][]ed25519.PublicKey) (*Server, *fakeNotifier) {
	f := &fakeNotifier{rc: notify.Receipt{Status: state.NotifyDelivered}}
	s := newServer(t, host("alpha"), false)
	s.Notify = f
	s.Signed = &hostkey.Verifier{Self: "beta", Keys: func(h string) []ed25519.PublicKey { return keys[h] }}
	s.HostKeys = func(h string) bool { return len(keys[h]) > 0 }
	return s, f
}

func postSigned(s *Server, body string, sign func(*http.Request, []byte)) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(body))
	if sign != nil {
		sign(req, []byte(body))
	}
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAHostWithKeysMustSign(t *testing.T) {
	k, pub := keyFor(t)
	other, _ := keyFor(t)
	s, f := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	body := `{"body":"x"}`
	sign := func(k *hostkey.Key, signer, target string) func(*http.Request, []byte) {
		return func(r *http.Request, b []byte) { k.SignRequest(r, b, signer, target, time.Now()) }
	}
	for name, c := range map[string]struct {
		sign func(*http.Request, []byte)
		want int
	}{
		"unsigned":                {nil, http.StatusUnauthorized},
		"signed with another key": {sign(other, "alpha", "beta"), http.StatusUnauthorized},
		"signed for another host": {sign(k, "alpha", "gamma"), http.StatusUnauthorized},
		"signed as another host":  {sign(k, "gamma", "beta"), http.StatusUnauthorized},
		"signed body changed": {func(r *http.Request, b []byte) {
			k.SignRequest(r, []byte(`{"body":"y"}`), "alpha", "beta", time.Now())
		}, http.StatusUnauthorized},
	} {
		if rec := postSigned(s, body, c.sign); rec.Code != c.want {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(f.got) != 0 {
		t.Fatalf("nothing refused was sent: %+v", f.got)
	}
	if rec := postSigned(s, body, sign(k, "alpha", "beta")); rec.Code != http.StatusOK || len(f.got) != 1 {
		t.Errorf("a good signature: %d %s", rec.Code, rec.Body)
	}
	// a captured request sent again
	req := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(body))
	k.SignRequest(req, []byte(body), "alpha", "beta", time.Now())
	h := req.Header.Clone()
	for i, want := range []int{http.StatusOK, http.StatusUnauthorized} {
		r := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(body))
		r.Header = h.Clone()
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("send %d: %d", i+1, rec.Code)
		}
	}
}

func TestAHostWithoutKeysIsLetThroughUntilItHasThem(t *testing.T) {
	_, pub := keyFor(t)
	s, f := signedServer(t, map[string][]ed25519.PublicKey{"gamma": {pub}}) // alpha has none
	if rec := postSigned(s, `{"body":"x"}`, nil); rec.Code != http.StatusOK || len(f.got) != 1 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	// a server that cannot check signatures refuses a host that has keys rather than letting it through
	s2, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	s2.Signed = nil
	if rec := postSigned(s2, `{"body":"x"}`, nil); rec.Code != http.StatusForbidden {
		t.Errorf("%d", rec.Code)
	}
}

// The real path: an engine that cannot send relays to another host's real handler with a signed request, and the signature is checked there.
func TestASignedRelayBetweenTwoHosts(t *testing.T) {
	ka, pa := keyFor(t)
	_, pb := keyFor(t)
	now := time.Now().UTC()
	mk := func(self string) (*notify.Engine, *notify.Sink) {
		d, _ := state.Open(filepath.Join(t.TempDir(), "s.db"))
		t.Cleanup(func() { d.Close() })
		m := &manifest.Manifest{Hosts: map[string]manifest.Host{"a": {Tailnet: "127.0.0.1"}, "b": {Tailnet: "127.0.0.1"}},
			Notifiers: map[string]manifest.Notifier{"n": {Kind: manifest.NotifierNtfy, Topic: "t", Endpoints: []string{"http://" + self}}}}
		e, _ := notify.New(notify.Config{Manifest: m, Self: self, Store: d})
		e.Now = func() time.Time { return now }
		s := notify.NewSink()
		e.Adapters["n"] = s.Adapter("n")
		return e, s
	}
	a, sa := mk("a")
	b, sb := mk("b")
	keys := map[string][]ed25519.PublicKey{"a": {pa}, "b": {pb}}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv := &http.Server{Handler: (&Server{Auth: host("a"), Notify: b, Signed: &hostkey.Verifier{Self: "b", Keys: func(h string) []ed25519.PublicKey { return keys[h] }},
		HostKeys: func(h string) bool { return len(keys[h]) > 0 }}).Handler()}
	go srv.Serve(ln)
	defer srv.Close()
	a.APIPort = ln.Addr().(*net.TCPAddr).Port
	sa.Fail("*", errors.New("a is cut off"))

	// unsigned: b refuses, and a keeps the message
	rc, _ := a.Send(context.Background(), notify.Message{Body: "unsigned"})
	if rc.Status != state.NotifyQueued || !strings.Contains(rc.Error, "HTTP 401") || len(sb.Deliveries()) != 0 {
		t.Fatalf("an unsigned relay from a host with keys: %+v", rc)
	}
	// signed: b sends it
	a.Sign = func(r *http.Request, body []byte, target string) error {
		return ka.SignRequest(r, body, "a", target, time.Now())
	}
	rc, _ = a.Send(context.Background(), notify.Message{Body: "signed"})
	if rc.Status != state.NotifyDelivered || len(sb.Deliveries()) != 1 || sb.Deliveries()[0].Message.Body != "signed" {
		t.Errorf("a signed relay: %+v", rc)
	}
	// and the queued one goes through on the next drain, signed
	now = now.Add(time.Minute)
	if n, _ := a.Drain(context.Background()); n != 1 || len(sb.Deliveries()) != 2 {
		t.Errorf("the queued message, signed on retry: %d", n)
	}
}
