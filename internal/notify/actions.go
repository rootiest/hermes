// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
)

const (
	maxActions    = 3 // what ntfy shows
	maxLabel      = 40
	maxArgs       = 8
	maxArgText    = 100
	maxActionsTTL = 168 * time.Hour
)

// sourceHost is the host in a source ("racknerd-2" or "racknerd-2/failover"): the host a button's operation runs on unless the action names another.
func sourceHost(source string) string {
	h, _, _ := strings.Cut(source, "/")
	return h
}

func (e *Engine) actionTTL() time.Duration {
	if a := e.policy.Actions; a != nil && a.TTL != "" {
		if d, err := time.ParseDuration(a.TTL); err == nil && d > 0 {
			return d
		}
	}
	return DefaultActionTTL
}

// checkActions refuses actions this host must not carry: any, until M4 serves the routes a press goes to, then only for the operations the manifest lists, a
// few of them, with plain labels and arguments, for a host that exists, and only from a host whose key the manifest lists, since a token is checked
// against those keys where it is pressed.
func (e *Engine) checkActions(actions []Action) error {
	if len(actions) == 0 {
		return nil
	}
	key, _ := e.hostKey()
	switch {
	case !e.ActionsEnabled:
		return errors.New("notification actions are not available yet: the routes a button press goes to come with M4")
	case e.policy.Actions == nil:
		return errors.New("this manifest allows no notification actions (notifications.actions.ops)")
	case len(actions) > maxActions:
		return fmt.Errorf("a notification carries at most %d actions", maxActions)
	case key == nil:
		return errors.New("actions need this host's key (hermes keys init)")
	case !e.keyListed(key):
		return fmt.Errorf("actions need this host's key in the manifest (hosts.%s.keys): the host that is pressed checks the token against it", e.Self)
	}
	for i, a := range actions {
		switch {
		case strings.TrimSpace(a.Label) == "" || len(a.Label) > maxLabel:
			return fmt.Errorf("action %d: a label of 1 to %d characters is required", i+1, maxLabel)
		case !slices.Contains(e.policy.Actions.Ops, a.Op):
			return fmt.Errorf("action %d: %q is not one of the operations the manifest allows", i+1, a.Op)
		case len(a.Args) > maxArgs:
			return fmt.Errorf("action %d: at most %d arguments", i+1, maxArgs)
		case a.ExpiresIn < 0 || time.Duration(a.ExpiresIn)*time.Second > min(e.actionTTL(), maxActionsTTL):
			return fmt.Errorf("action %d: expires_in is seconds, at most the manifest's ttl (%s)", i+1, e.actionTTL())
		}
		if a.Target != "" {
			if _, ok := e.Manifest.Hosts[a.Target]; !ok {
				return fmt.Errorf("action %d: the target %q is not a host of the manifest", i+1, a.Target)
			}
		}
		for k, v := range a.Args {
			if k == "" || len(k) > maxArgText || len(v) > maxArgText {
				return fmt.Errorf("action %d: an argument is at most %d characters", i+1, maxArgText)
			}
		}
	}
	return nil
}

// keyListed is whether the manifest lists key as this host's.
func (e *Engine) keyListed(key *hostkey.Key) bool {
	for _, pub := range e.Manifest.HostPublicKeys(e.Self) {
		if hostkey.FormatPublic(pub) == key.Public() {
			return true
		}
	}
	return false
}

// render signs a token for each action with this host's key: for the host that runs it (the host the message came from by default), issued by this host,
// which is the one that sends it, valid for the action's time or the manifest's. A relayed message's buttons are therefore signed by the host that relayed
// it: only the signer can be the issuer, and it is the host that checked the actions against the manifest.
func (e *Engine) render(m Message) ([]RenderedAction, error) {
	origin := sourceHost(m.Source)
	if origin == "" {
		origin = e.Self
	}
	port := e.APIPort
	if port <= 0 {
		port = DefaultAPIPort
	}
	key, _ := e.hostKey()
	if key == nil {
		return nil, errors.New("no host key to sign the actions with (hermes keys init)")
	}
	now := e.now()
	out := make([]RenderedAction, 0, len(m.Actions))
	for _, a := range m.Actions {
		if a.Target == "" {
			a.Target = origin
		}
		ttl := e.actionTTL()
		if a.ExpiresIn > 0 {
			ttl = time.Duration(a.ExpiresIn) * time.Second
		}
		tok, err := SignToken(key.Sign, ActionToken{Op: a.Op, Target: a.Target, Args: a.Args, IssuedBy: e.Self, Expires: now.Add(ttl).Unix()})
		if err != nil {
			return nil, err
		}
		base := "http://127.0.0.1:" + strconv.Itoa(port)
		if h, ok := e.Manifest.Hosts[a.Target]; ok && h.Tailnet != "" {
			base = "http://" + net.JoinHostPort(h.Tailnet, strconv.Itoa(port))
		}
		out = append(out, RenderedAction{Action: a, Token: tok, BaseURL: base, Confirm: ConfirmLink(base, tok)})
	}
	return out, nil
}

// VerifyAction checks a token a button press brought, as this host: its signature against its issuer's keys in the manifest, its expiry and target (this
// host), and uses its nonce.
func (e *Engine) VerifyAction(ctx context.Context, token string) (ActionToken, error) {
	var store NonceStore
	if e.Store != nil {
		store = e.Store
	}
	return VerifyToken(ctx, e.Manifest.HostPublicKeys, token, e.Self, e.now(), store)
}

// CheckAction checks a token as VerifyAction does but does not use its nonce: for the confirmation page, which a prefetch may open, so that only
// the press it leads to counts.
func (e *Engine) CheckAction(ctx context.Context, token string) (ActionToken, error) {
	return VerifyToken(ctx, e.Manifest.HostPublicKeys, token, e.Self, e.now(), nil)
}
