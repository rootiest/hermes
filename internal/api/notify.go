// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Notifier is what POST /v1/notify sends with. *notify.Engine is one.
type Notifier interface {
	Send(ctx context.Context, m notify.Message) (notify.Receipt, error)
}

const (
	maxNotifyBody = 64 << 10
	// notifyPerMinute is how many notifications one host may post in a minute: a loop in a script on one host must not be able to flood the owner.
	notifyPerMinute = 60
)

// originIDRE is what an id from another host looks like: the host and a random part.
var originIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{8,100}$`)

// notifyLimiter counts a host's posts in the current minute.
type notifyLimiter struct {
	mu     sync.Mutex
	window map[string]struct {
		start time.Time
		n     int
	}
}

func (l *notifyLimiter) allow(host string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.window == nil {
		l.window = map[string]struct {
			start time.Time
			n     int
		}{}
	}
	w := l.window[host]
	if now.Sub(w.start) >= time.Minute {
		w.start, w.n = now, 0
	}
	w.n++
	l.window[host] = w
	return w.n <= notifyPerMinute
}

// notifyPost handles POST /v1/notify, the one write endpoint before M4: it sends a notification, or, for a message marked as a relay, sends it from this host
// only. Only a host the manifest names may post (a device, the owner's included, and an unknown caller get the same refusal), the source is pinned to the
// caller, and a host is limited to a post a second on average. It changes nothing on the host beyond the notification log.
func (s *Server) notifyPost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if s.Notify == nil || id.Kind != "host" {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	if !s.notifyLimit.allow(id.Name, time.Now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many notifications from this host"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxNotifyBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the notification is too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading the request: " + err.Error()})
		return
	}
	if !s.signedBy(w, r, body, id.Name) {
		return
	}
	var m notify.Message
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a notification: " + err.Error()})
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a notification: more than one JSON value"})
		return
	}
	m.Source = pinSource(id.Name, m.Source)
	switch {
	case m.Relay && !originIDRE.MatchString(m.ID):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a relayed message carries the id its first host gave it"})
		return
	case !m.Relay:
		m.ID = "" // a host's own message is given an id here; only a relay brings one
	}
	rc, err := s.Notify.Send(r.Context(), m)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	code := http.StatusOK
	switch rc.Status {
	case state.NotifyQueued:
		code = http.StatusAccepted
	case state.NotifyRateLimited:
		code = http.StatusTooManyRequests
	case state.NotifyFailed:
		code = http.StatusBadGateway
	}
	writeJSON(w, code, rc)
}

// pinSource makes a message's source start with the host that posted it, so no host can speak as another. A component after a slash is kept
// ("failover" or "racknerd/failover" from racknerd become "racknerd/failover").
func pinSource(host, claimed string) string {
	claimed = strings.TrimSpace(claimed)
	if claimed == "" || claimed == host {
		return host
	}
	if _, after, ok := strings.Cut(claimed, "/"); ok {
		if after = strings.TrimSpace(after); after != "" {
			return host + "/" + after
		}
		return host
	}
	return host + "/" + claimed
}

// signedBy checks a write's signature when the calling host has keys in the manifest: it must be signed, for this host, by one of the caller's keys, recently,
// and only once. A host without keys is let through unsigned and logged once, so keys can be rolled out a host at a time.
func (s *Server) signedBy(w http.ResponseWriter, r *http.Request, body []byte, caller string) bool {
	if s.HostKeys == nil || !s.HostKeys(caller) {
		s.unsignedOnce.Do(func() { log.Printf("api: %s from %s is not signed: it has no key in the manifest", r.URL.Path, caller) })
		return true
	}
	if s.Signed == nil {
		log.Printf("api: refused %s from %s: it has keys but this host cannot check signatures", r.URL.Path, caller)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return false
	}
	if err := s.Signed.Verify(r, body, caller); err != nil {
		log.Printf("api: refused %s from %s: %v", r.URL.Path, caller, err)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "signature: " + err.Error()})
		return false
	}
	return true
}
