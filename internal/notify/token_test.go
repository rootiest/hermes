// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const testKey = "0123456789abcdef0123456789abcdef"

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
	tok, err := SignToken(testKey, tokenAt(now, 15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	store := &memNonces{}
	good := func(at time.Time, target string) (ActionToken, error) {
		return VerifyToken(ctx, testKey, tok, target, at, store)
	}
	for name, c := range map[string]struct {
		token, key, target string
		at                 time.Time
		want               error
	}{
		"tampered signature": {tok + "x", testKey, "atlas", now, ErrInvalidToken},
		"tampered payload":   {"x" + tok, testKey, "atlas", now, ErrInvalidToken},
		"wrong key":          {tok, "ffffffffffffffffffffffffffffffff", "atlas", now, ErrInvalidToken},
		"no key":             {tok, "", "atlas", now, ErrInvalidToken},
		"a short key":        {tok, "short", "atlas", now, ErrInvalidToken},
		"no dot":             {strings.ReplaceAll(tok, ".", ""), testKey, "atlas", now, ErrInvalidToken},
		"empty":              {"", testKey, "atlas", now, ErrInvalidToken},
		"not base64":         {"!!!.???", testKey, "atlas", now, ErrInvalidToken},
		"expired":            {tok, testKey, "atlas", now.Add(16 * time.Minute), ErrExpiredToken},
		"at the expiry":      {tok, testKey, "atlas", now.Add(15 * time.Minute), ErrExpiredToken},
		"wrong target":       {tok, testKey, "iolaus", now, ErrWrongTarget},
	} {
		if _, err := VerifyToken(ctx, c.key, c.token, c.target, c.at, store); !errors.Is(err, c.want) {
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
	if _, err := VerifyToken(ctx, testKey, tok, "", now, nil); err != nil {
		t.Errorf("%v", err)
	}
	if _, err := VerifyToken(ctx, testKey, tok, "", now, nil); err != nil {
		t.Errorf("no store, no replay protection: %v", err)
	}
	// a store that fails is an error, not a pass
	if _, err := VerifyToken(ctx, testKey, tok, "atlas", now, &memNonces{err: errors.New("disk")}); err == nil || errors.Is(err, ErrReplayToken) {
		t.Errorf("%v", err)
	}
}

func TestSigningNeedsAKeyAndACompleteToken(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	if _, err := SignToken("", tokenAt(now, time.Hour)); err == nil {
		t.Error("no key")
	}
	if _, err := SignToken("short", tokenAt(now, time.Hour)); err == nil {
		t.Error("a short key")
	}
	for name, mod := range map[string]func(*ActionToken){"no op": func(a *ActionToken) { a.Op = "" }, "no target": func(a *ActionToken) { a.Target = "" }, "no issuer": func(a *ActionToken) { a.IssuedBy = "" },
		"no expiry": func(a *ActionToken) { a.Expires = 0 }} {
		a := tokenAt(now, time.Hour)
		mod(&a)
		if _, err := SignToken(testKey, a); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	a, b := tokenAt(now, time.Hour), tokenAt(now, time.Hour)
	a.Nonce, b.Nonce = "", ""
	ta, _ := SignToken(testKey, a)
	tb, _ := SignToken(testKey, b)
	if ta == tb {
		t.Error("each token gets its own nonce")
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
	tok, _ := SignToken(testKey, tokenAt(now, 15*time.Minute))
	if _, err := VerifyToken(ctx, testKey, tok, "atlas", now, db); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyToken(ctx, testKey, tok, "atlas", now.Add(time.Minute), db); !errors.Is(err, ErrReplayToken) {
		t.Errorf("a second press: %v", err)
	}
	// a different token has a different nonce
	other, _ := SignToken(testKey, ActionToken{Op: "x", Target: "atlas", IssuedBy: "h", Expires: now.Add(time.Hour).Unix()})
	if _, err := VerifyToken(ctx, testKey, other, "atlas", now, db); err != nil {
		t.Errorf("%v", err)
	}
}

// With no key (or a short one) the HMAC is something anyone can compute, so a host without the action key must refuse every token, forged ones included.
func TestAHostWithoutTheKeyRefusesATokenSignedWithNoKey(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	raw, _ := json.Marshal(tokenAt(now, time.Hour))
	payload := base64.RawURLEncoding.EncodeToString(raw)
	for _, key := range []string{"", "short"} {
		forged := payload + "." + base64.RawURLEncoding.EncodeToString(mac(key, payload))
		if _, err := VerifyToken(context.Background(), key, forged, "atlas", now, nil); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("a token anyone could make, verified with key %q: %v", key, err)
		}
	}
}
