// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func newKey(t *testing.T) *hostkey.Key {
	t.Helper()
	k, err := hostkey.Generate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func pubOf(k *hostkey.Key) ed25519.PublicKey {
	pub, _ := hostkey.ParsePublic(k.Public())
	return pub
}

// keysOf is a manifest's HostPublicKeys for these hosts' keys.
func keysOf(byHost map[string]*hostkey.Key) func(string) []ed25519.PublicKey {
	return func(h string) []ed25519.PublicKey {
		if k, ok := byHost[h]; ok {
			return []ed25519.PublicKey{pubOf(k)}
		}
		return nil
	}
}

// giveKey gives an engine a key of its own that its manifest lists.
func giveKey(t *testing.T, e *Engine) *hostkey.Key {
	t.Helper()
	k := newKey(t)
	h := e.Manifest.Hosts[e.Self]
	h.Keys = append(h.Keys, k.Public())
	e.Manifest.Hosts[e.Self] = h
	e.Key = k
	return k
}

func tokenAt(now time.Time, ttl time.Duration) ActionToken {
	return ActionToken{Op: "failover.takeover", Target: "atlas", Args: map[string]string{"unit": "ha"}, IssuedBy: "heracles", Expires: now.Add(ttl).Unix(), Nonce: "fixed-nonce-1"}
}

type memNonces struct {
	used map[string]bool
	err  error
}

func (m *memNonces) ConsumeActionNonce(_ context.Context, nonce, _ string, _, _ time.Time) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	if m.used == nil {
		m.used = map[string]bool{}
	}
	was := m.used[nonce]
	m.used[nonce] = true
	return was, nil
}

func TestATokenIsVerifiedInTheDocumentedOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	heracles, iolaus := newKey(t), newKey(t)
	keys := keysOf(map[string]*hostkey.Key{"heracles": heracles, "iolaus": iolaus})
	tok, err := SignToken(heracles.Sign, tokenAt(now, 15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	payload, sig, _ := strings.Cut(tok, ".")
	flipped, _ := base64.RawURLEncoding.DecodeString(sig)
	flipped[0] ^= 1
	tampered := payload + "." + base64.RawURLEncoding.EncodeToString(flipped)
	// the same claims, signed by another host's key, or naming another issuer under heracles's signature
	byIolaus, _ := SignToken(iolaus.Sign, tokenAt(now, 15*time.Minute))
	reissued := tokenAt(now, 15*time.Minute)
	reissued.IssuedBy = "iolaus"
	raw, _ := json.Marshal(reissued)
	claimsIolaus := base64.RawURLEncoding.EncodeToString(raw) + "." + sig
	// heracles's key, but over the payload alone: what it signs for anything else must not pass for a token
	bare := payload + "." + base64.RawURLEncoding.EncodeToString(heracles.Sign([]byte(payload)))
	store := &memNonces{}
	good := func(at time.Time, target string) (ActionToken, error) {
		return VerifyToken(ctx, keys, tok, target, at, store)
	}
	for name, c := range map[string]struct {
		token, target string
		keys          func(string) []ed25519.PublicKey
		at            time.Time
		want          error
	}{
		"tampered signature":                    {tampered, "atlas", keys, now, ErrInvalidToken},
		"tampered payload":                      {"x" + tok, "atlas", keys, now, ErrInvalidToken},
		"signed by another host's key":          {byIolaus, "atlas", keys, now, ErrInvalidToken},
		"another issuer under its signature":    {claimsIolaus, "atlas", keys, now, ErrInvalidToken},
		"signed without the token context":      {bare, "atlas", keys, now, ErrInvalidToken},
		"an issuer the manifest has no key for": {tok, "atlas", keysOf(map[string]*hostkey.Key{"iolaus": iolaus}), now, ErrInvalidToken},
		"no keys at all":                        {tok, "atlas", nil, now, ErrInvalidToken},
		"no dot":                                {strings.ReplaceAll(tok, ".", ""), "atlas", keys, now, ErrInvalidToken},
		"empty":                                 {"", "atlas", keys, now, ErrInvalidToken},
		"not base64":                            {"!!!.???", "atlas", keys, now, ErrInvalidToken},
		"too long":                              {tok + strings.Repeat("A", maxToken), "atlas", keys, now, ErrInvalidToken},
		"expired":                               {tok, "atlas", keys, now.Add(16 * time.Minute), ErrExpiredToken},
		"at the expiry":                         {tok, "atlas", keys, now.Add(15 * time.Minute), ErrExpiredToken},
		"wrong target":                          {tok, "iolaus", keys, now, ErrWrongTarget},
	} {
		if _, err := VerifyToken(ctx, c.keys, c.token, c.target, c.at, store); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if len(store.used) != 0 {
		t.Fatalf("not one of those used the nonce up: %v", store.used)
	}
	// expired AND for another host: the expiry is what is said, and still nothing is used
	if _, err := good(now.Add(time.Hour), "iolaus"); !errors.Is(err, ErrExpiredToken) || len(store.used) != 0 {
		t.Errorf("%v %v", err, store.used)
	}
	got, err := good(now.Add(time.Minute), "atlas")
	if err != nil || got.Op != "failover.takeover" || got.Target != "atlas" || got.Args["unit"] != "ha" || got.IssuedBy != "heracles" {
		t.Fatalf("a good token: %+v %v", got, err)
	}
	if _, err := good(now.Add(2*time.Minute), "atlas"); !errors.Is(err, ErrReplayToken) {
		t.Errorf("a token works once: %v", err)
	}
	// without an expected target the target is not compared; without a store nothing is used
	if _, err := VerifyToken(ctx, keys, tok, "", now, nil); err != nil {
		t.Errorf("%v", err)
	}
	if _, err := VerifyToken(ctx, keys, tok, "", now, nil); err != nil {
		t.Errorf("no store, no replay protection: %v", err)
	}
	// a store that fails is an error, not a pass
	if _, err := VerifyToken(ctx, keys, tok, "atlas", now, &memNonces{err: errors.New("disk")}); err == nil || errors.Is(err, ErrReplayToken) {
		t.Errorf("%v", err)
	}
	// a token signed properly but longer than the limit is not even decoded
	long := tokenAt(now, 15*time.Minute)
	long.Args = map[string]string{"k": strings.Repeat("v", maxToken)}
	raw, _ = json.Marshal(long)
	lp := base64.RawURLEncoding.EncodeToString(raw)
	if _, err := VerifyToken(ctx, keys, lp+"."+base64.RawURLEncoding.EncodeToString(heracles.Sign([]byte(actionContext+lp))), "atlas", now, nil); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("a long token: %v", err)
	}
	// a rotation: the manifest lists the old key and the new one, and both verify
	next := newKey(t)
	both := func(h string) []ed25519.PublicKey { return []ed25519.PublicKey{pubOf(next), pubOf(heracles)} }
	if _, err := VerifyToken(ctx, both, tok, "atlas", now, nil); err != nil {
		t.Errorf("the old key, while it is still listed: %v", err)
	}
	// a revocation: the key is gone from the manifest, and every button it issued is void
	if _, err := VerifyToken(ctx, keysOf(map[string]*hostkey.Key{"heracles": next}), tok, "atlas", now, nil); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("a revoked key: %v", err)
	}
}

func TestSigningNeedsAKeyAndACompleteToken(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	k := newKey(t)
	if _, err := SignToken(nil, tokenAt(now, time.Hour)); err == nil || !strings.Contains(err.Error(), "hermes keys init") {
		t.Errorf("no key: %v", err)
	}
	for name, mod := range map[string]func(*ActionToken){"no op": func(a *ActionToken) { a.Op = "" }, "no target": func(a *ActionToken) { a.Target = "" }, "no issuer": func(a *ActionToken) { a.IssuedBy = "" },
		"no expiry": func(a *ActionToken) { a.Expires = 0 }} {
		a := tokenAt(now, time.Hour)
		mod(&a)
		if _, err := SignToken(k.Sign, a); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	a, b := tokenAt(now, time.Hour), tokenAt(now, time.Hour)
	a.Nonce, b.Nonce = "", ""
	ta, _ := SignToken(k.Sign, a)
	tb, _ := SignToken(k.Sign, b)
	if ta == tb {
		t.Error("each token gets its own nonce")
	}
	big := tokenAt(now, time.Hour)
	big.Args = map[string]string{"k": strings.Repeat("v", maxToken)}
	if _, err := SignToken(k.Sign, big); err == nil {
		t.Error("a token too long to verify is not made")
	}
}

func TestTheConfirmLinkOpensAPageAndEscapesTheToken(t *testing.T) {
	link := ConfirmLink("http://100.64.0.1:8421/", "a.b+c/d=")
	u, err := url.Parse(link)
	if err != nil || u.Path != "/v1/act/confirm" || u.Query().Get("token") != "a.b+c/d=" || u.Host != "100.64.0.1:8421" {
		t.Errorf("%s %v", link, err)
	}
}

func TestTheNonceStoreInTheStateDatabase(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	k := newKey(t)
	keys := keysOf(map[string]*hostkey.Key{"heracles": k, "h": k})
	tok, _ := SignToken(k.Sign, tokenAt(now, 15*time.Minute))
	if _, err := VerifyToken(ctx, keys, tok, "atlas", now, db); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyToken(ctx, keys, tok, "atlas", now.Add(time.Minute), db); !errors.Is(err, ErrReplayToken) {
		t.Errorf("a second press: %v", err)
	}
	// a different token has a different nonce
	other, _ := SignToken(k.Sign, ActionToken{Op: "x", Target: "atlas", IssuedBy: "h", Expires: now.Add(time.Hour).Unix()})
	if _, err := VerifyToken(ctx, keys, other, "atlas", now, db); err != nil {
		t.Errorf("%v", err)
	}
}
