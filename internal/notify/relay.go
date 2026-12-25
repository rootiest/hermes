// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// newID makes the id a message carries from the host that first took it: the host and 16 random bytes.
func (e *Engine) newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil { // never in practice; the clock keeps ids distinct if it happens
		return fmt.Sprintf("%s-%x", e.Self, e.now().UnixNano())
	}
	return e.Self + "-" + hex.EncodeToString(b[:])
}

func (e *Engine) relayOn() bool { return e.Relay }

func (e *Engine) expireAfter() time.Duration {
	if e.ExpireAfter > 0 {
		return e.ExpireAfter
	}
	return DefaultExpireAfter
}

// relayTimeout is how long a host waits for the answer of one it asks to send a message.
func (e *Engine) relayTimeout() time.Duration {
	if e.RelayTimeout > 0 {
		return e.RelayTimeout
	}
	return DefaultRelayTimeout
}

// peers lists the other hosts that have an address, in name order.
func (e *Engine) peers() []string {
	var out []string
	for name, h := range e.Manifest.Hosts {
		if name != e.Self && h.Tailnet != "" && h.ServesAPI() {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// relay asks the other hosts, one after another, to send a message this host could not: through POST /v1/notify, marked as a relay so the host that takes it
// sends from there only, never keeps it and never passes it on. It stops at the first host that has the message (delivered, or already taken under its
// id). A host that answers "failed" or cannot be reached is the next to try.
func (e *Engine) relay(ctx context.Context, m Message) (attempts []state.NotifyAttempt, ok bool, lastErr string) {
	m.Relay = true
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, false, err.Error()
	}
	port := e.APIPort
	if port <= 0 {
		port = DefaultAPIPort
	}
	hc := e.Client
	if hc == nil {
		hc = &http.Client{Timeout: attemptTimeout}
	}
	for _, peer := range e.peers() {
		if ctx.Err() != nil {
			lastErr = ctx.Err().Error()
			break
		}
		endpoint := "http://" + net.JoinHostPort(e.Manifest.Hosts[peer].Tailnet, strconv.Itoa(port)) + "/v1/notify"
		err := e.askPeer(ctx, hc, peer, endpoint, raw)
		at := state.NotifyAttempt{At: e.now(), Notifier: "relay:" + peer, Endpoint: endpoint, OK: err == nil}
		if err != nil {
			at.Error = e.redact(err.Error())
			lastErr = peer + ": " + at.Error
		}
		attempts = append(attempts, at)
		if err == nil {
			return attempts, true, ""
		}
	}
	return attempts, false, lastErr
}

func (e *Engine) askPeer(ctx context.Context, hc *http.Client, peer, endpoint string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, e.relayTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if _, sign := e.hostKey(); sign != nil {
		if err := sign(req, body, peer); err != nil {
			return fmt.Errorf("signing: %w", err)
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var rc Receipt
	if err := json.Unmarshal(b, &rc); err != nil {
		return fmt.Errorf("an answer that is not a receipt: %v", err)
	}
	switch rc.Status {
	case state.NotifyDelivered, state.NotifySuppressed: // suppressed: the peer sent the same thing a moment ago
		return nil
	}
	return fmt.Errorf("the host answered %s: %s", rc.Status, rc.Error)
}
