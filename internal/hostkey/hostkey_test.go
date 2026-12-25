// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hostkey

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Unix(1_760_000_000, 0)

func newKey(t *testing.T) *Key {
	t.Helper()
	k, err := Generate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func pubOf(t *testing.T, k *Key) ed25519.PublicKey {
	t.Helper()
	p, err := ParsePublic(k.Public())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAKeyIsMadeOnceKeptPrivateAndReadBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "host.key")
	k, err := Generate(path)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode %o", st.Mode().Perm())
	}
	if _, err := Generate(path); err == nil || !strings.Contains(err.Error(), "never replaced") {
		t.Errorf("a key is never replaced: %v", err)
	}
	back, err := Load(path)
	if err != nil || back.Public() != k.Public() {
		t.Fatalf("%v", err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("no temporary file is left: %v", entries)
	}
	os.Chmod(path, 0o640)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Errorf("a key others can read is refused: %v", err)
	}
	os.Chmod(path, 0o600)
	os.WriteFile(path, []byte("not a key"), 0o600)
	if _, err := Load(path); err == nil {
		t.Error("garbage is refused")
	}
	if a, b := newKey(t), newKey(t); a.Public() == b.Public() {
		t.Error("two keys are different")
	}
}

func TestPublicKeysRoundTrip(t *testing.T) {
	k := newKey(t)
	if !strings.HasPrefix(k.Public(), "ed25519:") || len(Fingerprint(pubOf(t, k))) != 16 {
		t.Errorf("%s", k.Public())
	}
	for _, bad := range []string{"", "rsa:AAAA", "ed25519:", "ed25519:!!!", "ed25519:" + strings.Repeat("A", 40)} {
		if _, err := ParsePublic(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

type rig struct {
	t      *testing.T
	a, b   *Key
	v      *Verifier
	now    time.Time
	keysOf map[string][]ed25519.PublicKey
}

func newRig(t *testing.T) *rig {
	r := &rig{t: t, a: newKey(t), b: newKey(t), now: t0}
	r.keysOf = map[string][]ed25519.PublicKey{"atlas": {pubOf(t, r.a)}, "hestia": {pubOf(t, r.b)}}
	r.v = &Verifier{Self: "heracles", Keys: func(h string) []ed25519.PublicKey { return r.keysOf[h] }, Now: func() time.Time { return r.now }}
	return r
}

func req(method, url string, body []byte) *http.Request {
	return httptest.NewRequest(method, url, bytes.NewReader(body))
}

func (r *rig) signed(k *Key, signer, target, url string, body []byte, at time.Time) *http.Request {
	r.t.Helper()
	q := req("POST", url, body)
	if err := k.SignRequest(q, body, signer, target, at); err != nil {
		r.t.Fatal(err)
	}
	return q
}

func TestASignedRequestVerifiesOnceAtItsTarget(t *testing.T) {
	r := newRig(t)
	body := []byte(`{"body":"x"}`)
	q := r.signed(r.a, "atlas", "heracles", "/v1/notify", body, t0)
	if err := r.v.Verify(q, body, "atlas"); err != nil {
		t.Fatal(err)
	}
	if err := r.v.Verify(q, body, "atlas"); !errors.Is(err, ErrReplay) {
		t.Errorf("the same request again: %v", err)
	}
	// a second, fresh request is fine
	if err := r.v.Verify(r.signed(r.a, "atlas", "heracles", "/v1/notify", body, t0), body, "atlas"); err != nil {
		t.Error(err)
	}
}

func TestWhatASignatureMustNotSurvive(t *testing.T) {
	r := newRig(t)
	body := []byte(`{"body":"x"}`)
	good := func() *http.Request { return r.signed(r.a, "atlas", "heracles", "/v1/notify", body, t0) }
	for name, c := range map[string]struct {
		q      *http.Request
		body   []byte
		caller string
		want   error
	}{
		"unsigned":                     {req("POST", "/v1/notify", body), body, "atlas", ErrNoSignature},
		"a changed body":               {good(), []byte(`{"body":"y"}`), "atlas", ErrBadSignature},
		"sent by another host":         {good(), body, "hestia", ErrWrongSigner},
		"signed for another host":      {r.signed(r.a, "atlas", "iolaus", "/v1/notify", body, t0), body, "atlas", ErrBadSignature},
		"another path":                 {func() *http.Request { q := good(); q.URL.Path = "/v1/act"; return q }(), body, "atlas", ErrBadSignature},
		"another method":               {func() *http.Request { q := good(); q.Method = "PUT"; return q }(), body, "atlas", ErrBadSignature},
		"a query added":                {func() *http.Request { q := good(); q.URL.RawQuery = "x=1"; return q }(), body, "atlas", ErrBadSignature},
		"signed by another host's key": {r.signed(r.b, "atlas", "heracles", "/v1/notify", body, t0), body, "atlas", ErrBadSignature},
		"too old":                      {r.signed(r.a, "atlas", "heracles", "/v1/notify", body, t0.Add(-MaxSkew-time.Second)), body, "atlas", ErrStale},
		"from the future":              {r.signed(r.a, "atlas", "heracles", "/v1/notify", body, t0.Add(MaxSkew+time.Second)), body, "atlas", ErrStale},
		"a host with no keys":          {r.signed(r.a, "iolaus", "heracles", "/v1/notify", body, t0), body, "iolaus", ErrBadSignature},
	} {
		if err := r.v.Verify(c.q, c.body, c.caller); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	// a refused request does not use up its nonce: the genuine one with the same header still verifies
	q := good()
	tampered := req("POST", "/v1/notify", []byte("other"))
	tampered.Header = q.Header.Clone()
	if err := r.v.Verify(tampered, []byte("other"), "atlas"); !errors.Is(err, ErrBadSignature) {
		t.Fatal(err)
	}
	if err := r.v.Verify(q, body, "atlas"); err != nil {
		t.Errorf("the genuine request after a forged one with its nonce: %v", err)
	}
}

func TestMalformedHeadersAreRefused(t *testing.T) {
	r := newRig(t)
	sig := strings.Repeat("A", 86) + "=="
	for _, h := range []string{
		"garbage", "host=atlas", "host=atlas; created=1; nonce=" + strings.Repeat("a", 32),
		"host=atlas; created=x; nonce=" + strings.Repeat("a", 32) + "; sig=" + sig,
		"host=atlas; created=1; nonce=short; sig=" + sig,
		"host=atlas; created=1; nonce=" + strings.Repeat("z", 32) + "; sig=" + sig,
		"host=atlas; created=1; nonce=" + strings.Repeat("a", 32) + "; sig=AAAA",
		"host=atlas; host=hestia; created=1; nonce=" + strings.Repeat("a", 32) + "; sig=" + sig,
		"host=atlas; created=1; nonce=" + strings.Repeat("a", 32) + "; sig=" + sig + "; extra=1",
	} {
		q := req("POST", "/v1/notify", nil)
		q.Header.Set(Header, h)
		if err := r.v.Verify(q, nil, "atlas"); !errors.Is(err, ErrMalformed) {
			t.Errorf("%q: %v", h, err)
		}
	}
}

func TestDuringARotationEitherKeyVerifies(t *testing.T) {
	r := newRig(t)
	next := newKey(t)
	r.keysOf["atlas"] = append(r.keysOf["atlas"], pubOf(t, next))
	for i, k := range []*Key{r.a, next} {
		if err := r.v.Verify(r.signed(k, "atlas", "heracles", "/v1/notify", nil, t0), nil, "atlas"); err != nil {
			t.Errorf("key %d: %v", i, err)
		}
	}
	// the old key is dropped: it no longer verifies
	r.keysOf["atlas"] = []ed25519.PublicKey{pubOf(t, next)}
	if err := r.v.Verify(r.signed(r.a, "atlas", "heracles", "/v1/notify", nil, t0), nil, "atlas"); !errors.Is(err, ErrBadSignature) {
		t.Errorf("a revoked key: %v", err)
	}
}

func TestNoncesAreForgottenOnceTheyCouldNotPassTheClockAnyway(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 50; i++ {
		r.v.Verify(r.signed(r.a, "atlas", "heracles", "/v1/notify", nil, t0), nil, "atlas")
	}
	r.now = t0.Add(MaxSkew + 2*time.Second)
	r.v.Verify(r.signed(r.a, "atlas", "heracles", "/v1/notify", nil, r.now), nil, "atlas")
	if n := len(r.v.nonces); n != 1 {
		t.Errorf("old nonces are dropped: %d remembered", n)
	}
}

func TestSigningRefusesNamesThatCouldBreakTheHeader(t *testing.T) {
	k := newKey(t)
	for _, c := range [][2]string{{"", "b"}, {"a", ""}, {"a;b", "c"}, {"a", "b\nc"}, {"a b", "c"}, {"a=b", "c"}} {
		if err := k.SignRequest(req("POST", "/x", nil), nil, c[0], c[1], t0); err == nil {
			t.Errorf("%q must be refused", c)
		}
	}
}

func TestTheVerifierChecksTheRequestWasSignedForItself(t *testing.T) {
	r := newRig(t)
	r.v.Self = "iolaus"
	if err := r.v.Verify(r.signed(r.a, "atlas", "iolaus", "/v1/notify", nil, t0), nil, "atlas"); err != nil {
		t.Errorf("signed for iolaus, checked by iolaus: %v", err)
	}
	if err := r.v.Verify(r.signed(r.a, "atlas", "heracles", "/v1/notify", nil, t0), nil, "atlas"); !errors.Is(err, ErrBadSignature) {
		t.Errorf("signed for heracles, checked by iolaus: %v", err)
	}
}

func TestRememberedNoncesAreNotGoneThroughOnEveryRequest(t *testing.T) {
	r := newRig(t)
	verify := func() {
		t.Helper()
		if err := r.v.Verify(r.signed(r.a, "atlas", "heracles", "/v1/notify", nil, r.now), nil, "atlas"); err != nil {
			t.Fatal(err)
		}
	}
	verify()
	r.v.nonces["old"] = t0.Add(-time.Second)
	r.now = t0.Add(pruneEvery - time.Second)
	if verify(); len(r.v.nonces) != 3 {
		t.Errorf("within %s nothing is gone through: %d remembered", pruneEvery, len(r.v.nonces))
	}
	r.now = t0.Add(pruneEvery)
	if verify(); len(r.v.nonces) != 3 {
		t.Errorf("after it the old one is dropped: %d remembered", len(r.v.nonces))
	}
	// a clock set back does not stop it until the clock is where it was
	r.v.nonces["old"] = t0.Add(-3 * time.Hour)
	r.now = t0.Add(-2 * time.Hour)
	verify()
	if _, ok := r.v.nonces["old"]; ok {
		t.Error("after the clock was set back the old ones are kept")
	}
}
