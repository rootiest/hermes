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
// few of them, with plain labels and arguments, for a host that exists, and signed with a key this host has.
func (e *Engine) checkActions(actions []Action) error {
	if len(actions) == 0 {
		return nil
	}
	switch {
	case !e.ActionsEnabled:
		return errors.New("notification actions are not available yet: the routes a button press goes to come with M4")
	case e.policy.Actions == nil:
		return errors.New("this manifest allows no notification actions (notifications.actions.ops)")
	case len(actions) > maxActions:
		return fmt.Errorf("a notification carries at most %d actions", maxActions)
	case len(e.actionKey) < minActionKeyLen:
		return errors.New("actions need the action key (secrets: action_key) on this host")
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

// render signs a token for each action: for the host that runs it, issued by the host that sent the message, valid for the action's time or the manifest's.
func (e *Engine) render(m Message) ([]RenderedAction, error) {
	origin := sourceHost(m.Source)
	if origin == "" {
		origin = e.Self
	}
	port := e.APIPort
	if port <= 0 {
		port = DefaultAPIPort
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
		tok, err := SignToken(e.actionKey, ActionToken{Op: a.Op, Target: a.Target, Args: a.Args, IssuedBy: origin, Expires: now.Add(ttl).Unix()})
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

// VerifyAction checks a token a button press brought, as this host: its signature, expiry and target (this host), and uses its nonce.
func (e *Engine) VerifyAction(ctx context.Context, token string) (ActionToken, error) {
	var store NonceStore
	if e.Store != nil {
		store = e.Store
	}
	return VerifyToken(ctx, e.actionKey, token, e.Self, e.now(), store)
}
