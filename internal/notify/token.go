// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// DefaultActionTTL is how long a button stays valid unless the manifest says otherwise: a forgotten question cannot be answered next week.
const DefaultActionTTL = time.Hour

// Action is a button a notification carries: an operation, the host that runs it and its arguments. What an operation does is M4's; here it is carried,
// signed and rendered.
type Action struct {
	Label     string            `json:"label"`
	Op        string            `json:"op"`
	Target    string            `json:"target,omitempty"` // the host that runs it; the sending host by default
	Args      map[string]string `json:"args,omitempty"`
	ExpiresIn int               `json:"expires_in,omitempty"` // seconds the button stays valid, at most the manifest's ttl (a duration would be nanoseconds on the wire)
}

// ActionToken is what a button presses: signed with the host key of the host that issued it, and checked with that host's keys in the manifest, so no
// secret is shared between hosts and removing a host's key from the manifest voids every button it issued.
type ActionToken struct {
	Op       string            `json:"op"`
	Target   string            `json:"target"`
	Args     map[string]string `json:"args,omitempty"`
	IssuedBy string            `json:"issued_by"` // the host that signed it
	Expires  int64             `json:"expires"`
	Nonce    string            `json:"nonce"`
}

// RenderedAction is an Action with its token and where a press goes.
type RenderedAction struct {
	Action
	Token   string // the signed token
	BaseURL string // the target host's API
	Confirm string // a link to a page that asks before acting, for a channel without buttons
}

// NonceStore remembers which nonces have been used.
type NonceStore interface {
	ConsumeActionNonce(ctx context.Context, nonce, op string, now, expires time.Time) (alreadyUsed bool, err error)
}

// Why a token is refused.
var (
	ErrInvalidToken = errors.New("invalid action token")
	ErrExpiredToken = errors.New("expired action token")
	ErrWrongTarget  = errors.New("action token is for another host")
	ErrReplayToken  = errors.New("action token already used")
)

func newNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// maxToken bounds a token before it is decoded: three short actions' worth of JSON, in base64, with a signature.
const maxToken = 4096

// actionContext separates what an action token signs from what a signed request does (hostkey's "hermes-request-v1"), so one can never pass for the
// other.
const actionContext = "hermes-action-v1\n"

// SignToken makes "<payload>.<signature>" (both base64url): the token as JSON and its ed25519 signature by sign, the issuing host's key. A token needs an
// operation, a target, an issuer and an expiry; the nonce is made when it has none.
func SignToken(sign func(msg []byte) []byte, t ActionToken) (string, error) {
	if sign == nil {
		return "", errors.New("no host key to sign an action token with (hermes keys init)")
	}
	if t.Op == "" || t.Target == "" || t.IssuedBy == "" || t.Expires <= 0 {
		return "", errors.New("an action token needs an operation, a target, an issuer and an expiry")
	}
	if t.Nonce == "" {
		var err error
		if t.Nonce, err = newNonce(); err != nil {
			return "", err
		}
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	tok := payload + "." + base64.RawURLEncoding.EncodeToString(sign([]byte(actionContext+payload)))
	if len(tok) > maxToken {
		return "", fmt.Errorf("an action token is at most %d bytes", maxToken)
	}
	return tok, nil
}

// VerifyToken checks a token in this order: that it is complete, that its signature verifies with one of its issuer's keys (keys, from the manifest; an
// issuer with none signs nothing), that it has not expired, that it is for expectedTarget (when that is not empty), and last that its nonce has not been used
// (when there is a store), which uses it. Nothing in the payload but the issuer's name is used before the signature holds, and a token that is expired or
// for another host never uses up its nonce.
func VerifyToken(ctx context.Context, keys func(host string) []ed25519.PublicKey, token, expectedTarget string, now time.Time, store NonceStore) (ActionToken, error) {
	if keys == nil || len(token) > maxToken {
		return ActionToken{}, ErrInvalidToken
	}
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sig == "" {
		return ActionToken{}, ErrInvalidToken
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || len(got) != ed25519.SignatureSize {
		return ActionToken{}, ErrInvalidToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ActionToken{}, ErrInvalidToken
	}
	var t ActionToken
	if err := json.Unmarshal(raw, &t); err != nil || t.Op == "" || t.Target == "" || t.IssuedBy == "" || t.Nonce == "" || t.Expires <= 0 {
		return ActionToken{}, ErrInvalidToken
	}
	signed := false
	for _, pub := range keys(t.IssuedBy) {
		if ed25519.Verify(pub, []byte(actionContext+payload), got) {
			signed = true
			break
		}
	}
	if !signed {
		return ActionToken{}, ErrInvalidToken
	}
	exp := time.Unix(t.Expires, 0).UTC()
	if !now.Before(exp) {
		return ActionToken{}, ErrExpiredToken
	}
	if expectedTarget != "" && t.Target != expectedTarget {
		return ActionToken{}, fmt.Errorf("%w: it is for %q and this is %q", ErrWrongTarget, t.Target, expectedTarget)
	}
	if store != nil {
		used, err := store.ConsumeActionNonce(ctx, t.Nonce, t.Op, now, exp)
		if err != nil {
			return ActionToken{}, err
		}
		if used {
			return ActionToken{}, ErrReplayToken
		}
	}
	return t, nil
}

// ConfirmLink is the address of the page that asks before running an action: opening it does nothing, because chat apps and browsers prefetch links.
func ConfirmLink(baseURL, token string) string {
	return strings.TrimRight(baseURL, "/") + "/v1/act/confirm?token=" + url.QueryEscape(token)
}
