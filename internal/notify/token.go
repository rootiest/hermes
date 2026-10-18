// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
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

// ActionToken is what a button presses: signed, so only a host with the action key can make one.
type ActionToken struct {
	Op       string            `json:"op"`
	Target   string            `json:"target"`
	Args     map[string]string `json:"args,omitempty"`
	IssuedBy string            `json:"issued_by"`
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

func mac(key, payload string) []byte {
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte(payload))
	return h.Sum(nil)
}

// SignToken makes "<payload>.<signature>" (both base64url): the token as JSON and its HMAC-SHA256 under key. A token needs an operation, a target, an issuer and
// an expiry; the nonce is made when it has none.
func SignToken(key string, t ActionToken) (string, error) {
	if len(key) < minActionKeyLen {
		return "", errors.New("no action key (secrets: action_key)")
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
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac(key, payload)), nil
}

// VerifyToken checks a token in this order: the signature, that it is complete, that it has not expired, that it is for expectedTarget (when that is not
// empty), and last that its nonce has not been used (when there is a store), which uses it. A token for another host or an expired one therefore never uses
// up its nonce.
func VerifyToken(ctx context.Context, key, token, expectedTarget string, now time.Time, store NonceStore) (ActionToken, error) {
	if len(key) < minActionKeyLen {
		return ActionToken{}, ErrInvalidToken
	}
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sig == "" {
		return ActionToken{}, ErrInvalidToken
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, mac(key, payload)) {
		return ActionToken{}, ErrInvalidToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ActionToken{}, ErrInvalidToken
	}
	var t ActionToken
	if err := json.Unmarshal(raw, &t); err != nil || t.Op == "" || t.Target == "" || t.Nonce == "" || t.Expires <= 0 {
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
