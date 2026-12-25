// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"crypto/ed25519"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// captureLog collects what is logged until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

// readsRig is alpha's API, serving heracles a replica (/v1/replica/svc) and lending it a service (/v1/lend/gitea), with a key listed for heracles.
type readsRig struct {
	s     *Server
	key   *hostkey.Key
	paths []string // every kind of read
}

func newReadsRig(t *testing.T) *readsRig {
	t.Helper()
	root := t.TempDir()
	tree := filepath.Join(root, "tree")
	os.MkdirAll(tree, 0o755)
	os.WriteFile(filepath.Join(tree, "a b+c"), []byte("A"), 0o644)
	plain := filepath.Join(root, "d0")
	os.WriteFile(plain, []byte("bolt"), 0o600)
	trees := []replicate.TreeSubject{{Name: "data", Root: tree}}
	r := &readsRig{}
	s, o := replicaServer(t, fallback(), true)
	o.Services[0].Trees = trees
	l := &replicate.Lender{Out: filepath.Join(root, "lend")}
	if err := l.Lend(t.Context(), "heracles", []replicate.OwnerService{{Name: "gitea", Subjects: []replicate.Subject{{Name: "d0", Src: plain, Plain: true}}, Trees: trees}}, time.Minute); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	s.Lend = l
	k, pub := keyFor(t)
	keys := map[string][]ed25519.PublicKey{"heracles": {pub}}
	s.Signed = &hostkey.Verifier{Self: "alpha", Keys: func(h string) []ed25519.PublicKey { return keys[h] }}
	r.s, r.key = s, k
	for _, tree := range []string{"/v1/replica/svc", "/v1/lend/gitea"} { // a tree's description first: its files are served from it
		r.paths = append(r.paths, tree, tree+"/tree/data", tree+"/tree/data/file?path=a+b%2Bc")
	}
	r.paths = append(r.paths, "/v1/replica/svc/"+o.Current("svc").Gen+"/live.db", "/v1/lend/gitea/"+l.Current("gitea").Gen+"/d0")
	return r
}

func (r *readsRig) get(path string, sign func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if sign != nil {
		sign(req)
	}
	rec := httptest.NewRecorder()
	r.s.Handler().ServeHTTP(rec, req)
	return rec
}

func signRead(k *hostkey.Key, signer, target string, at time.Time) func(*http.Request) {
	return func(req *http.Request) { k.SignRequest(req, nil, signer, target, at) }
}

func TestSignedReadsAreServedWithTheSwitchOnAndOff(t *testing.T) {
	for _, require := range []bool{false, true} {
		r := newReadsRig(t)
		r.s.RequireSignedReads = require
		logged := captureLog(t)
		for _, p := range r.paths {
			if rec := r.get(p, signRead(r.key, "heracles", "alpha", time.Now())); rec.Code != http.StatusOK {
				t.Errorf("require %v: %s: %d %s", require, p, rec.Code, rec.Body)
			}
		}
		if got := logged.String(); strings.Count(got, "replica reads from heracles are signed") != 1 || strings.Contains(got, "without a good signature") {
			t.Errorf("require %v: said once: %q", require, got)
		}
	}
}

func TestWithoutTheSwitchEveryReadIsServedAndWhatIsNotSignedIsLogged(t *testing.T) {
	r := newReadsRig(t)
	other, _ := keyFor(t)
	logged := captureLog(t)
	for i := 0; i < 3; i++ {
		for _, p := range r.paths {
			for name, sign := range map[string]func(*http.Request){
				"unsigned":           nil,
				"a key not listed":   signRead(other, "heracles", "alpha", time.Now()),
				"a clock far behind": signRead(r.key, "heracles", "alpha", time.Now().Add(-time.Hour)),
			} {
				if rec := r.get(p, sign); rec.Code != http.StatusOK {
					t.Errorf("%s: %s: %d %s", name, p, rec.Code, rec.Body)
				}
			}
		}
	}
	if got := logged.String(); strings.Count(got, "\n") != 2 || !strings.Contains(got, "served 1 replica read(s) from heracles without a good signature, the last \"/v1/replica/svc\": the request is not signed") {
		t.Errorf("one line for the unsigned and one for the refusable signatures: %q", got)
	}
}

func TestWithTheSwitchOnlyAFallbacksOwnSignatureIsServed(t *testing.T) {
	r := newReadsRig(t)
	r.s.RequireSignedReads = true
	other, _ := keyFor(t)
	logged := captureLog(t)
	for _, p := range r.paths {
		for name, sign := range map[string]func(*http.Request){
			"unsigned":                nil,
			"a key not listed":        signRead(other, "heracles", "alpha", time.Now()),
			"signed as another host":  signRead(r.key, "atlas", "alpha", time.Now()),
			"signed for another host": signRead(r.key, "heracles", "beta", time.Now()),
			"too old":                 signRead(r.key, "heracles", "alpha", time.Now().Add(-time.Hour)),
			"a malformed header":      func(q *http.Request) { q.Header.Set(hostkey.Header, "x") },
		} {
			if rec := r.get(p, sign); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "signature: ") {
				t.Errorf("%s: %s: %d %s", name, p, rec.Code, rec.Body)
			}
		}
		// a signature is good once, for the path it was made for
		req := httptest.NewRequest(http.MethodGet, p, nil)
		signRead(r.key, "heracles", "alpha", time.Now())(req)
		reuse := func(q *http.Request) { q.Header = req.Header.Clone() }
		if rec := r.get("/v1/replica/svc/tree/nope", reuse); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: another path: %d", p, rec.Code)
		}
		if rec := r.get(p, reuse); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body)
		}
		if rec := r.get(p, reuse); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: a second time: %d", p, rec.Code)
		}
	}
	if got := logged.String(); !strings.Contains(got, "refused 1 replica read(s) from heracles") || strings.Contains(got, "served") {
		t.Errorf("the log: %q", got)
	}
	// a host that is not a fallback of the service gets the refusal it always got, signed or not
	r.s.Auth = callerAuth{Identity{Name: "atlas", Kind: "host"}}
	if rec := r.get("/v1/replica/svc", signRead(r.key, "atlas", "alpha", time.Now())); rec.Code != http.StatusForbidden {
		t.Errorf("not a fallback: %d", rec.Code)
	}
	// and what the host only lists is open to every caller the API knows
	if rec := r.get("/v1/replica", nil); rec.Code != http.StatusOK {
		t.Errorf("the status: %d", rec.Code)
	}
	r.s.Auth, r.s.Signed = callerAuth{fallback()}, nil
	if rec := r.get("/v1/replica/svc", signRead(r.key, "heracles", "alpha", time.Now())); rec.Code != http.StatusForbidden {
		t.Errorf("a host that cannot check signatures: %d", rec.Code)
	}
}

func TestReadsWithoutAGoodSignatureAreLoggedOnceAnHourWithACount(t *testing.T) {
	logged := captureLog(t)
	var l readSignatures
	at := time.Now()
	for i := 0; i < 1000; i++ {
		l.note("heracles", "/v1/replica/svc", hostkey.ErrNoSignature, false, at.Add(time.Duration(i)*time.Second))
	}
	l.note("atlas", "/v1/replica/svc", hostkey.ErrNoSignature, false, at) // each host on its own
	if n := strings.Count(logged.String(), "\n"); n != 2 {
		t.Errorf("%d lines: %q", n, logged)
	}
	logged.Reset()
	l.note("heracles", "/v1/lend/gitea", hostkey.ErrNoSignature, false, at.Add(readLogEvery))
	if got := logged.String(); !strings.Contains(got, "served 1000 replica read(s) from heracles") || !strings.Contains(got, "/v1/lend/gitea") {
		t.Errorf("the next hour: %q", got)
	}
}
