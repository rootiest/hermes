// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/ntfy"
)

// Adapter delivers a message to one endpoint of one notifier.
type Adapter interface {
	Send(ctx context.Context, endpoint, secret string, m Message) error
}

// NtfyAdapter publishes to an ntfy topic. The request is the one the bash alert scripts make (a bearer token, Title, Priority and Tags headers, the body as
// the text) through internal/ntfy, which keeps the token out of every error.
type NtfyAdapter struct {
	Topic  string
	Client *http.Client
}

// Send posts m to <endpoint>/<topic>.
func (a *NtfyAdapter) Send(ctx context.Context, endpoint, secret string, m Message) error {
	sev, ok := manifest.SeverityByName(m.Severity)
	if !ok {
		return fmt.Errorf("ntfy: unknown severity %q", m.Severity)
	}
	body := m.Body
	if body == "" {
		body = m.Title
	}
	s := &ntfy.Sender{URL: strings.TrimRight(endpoint, "/"), Topic: strings.Trim(a.Topic, "/"), Token: secret, HTTP: a.Client}
	return s.Send(ctx, ntfy.Message{Title: headerText(m.Title), Body: body, Tags: plainTags(m.Tags), Priority: sev.NtfyPriority, Actions: ntfyActions(m.Rendered), Click: m.Link})
}

// ntfyActions is the Actions header: one http button per action that POSTs the token to the target host's /v1/act (the phone is an owner device on the
// tailnet, so the API's identity check applies) and clears the notification when pressed.
func ntfyActions(acts []RenderedAction) string {
	parts := make([]string, 0, len(acts))
	for _, a := range acts {
		parts = append(parts, fmt.Sprintf("http, %s, %s/v1/act, method=POST, headers.Content-Type=application/json, body='{\"token\":\"%s\"}', clear=true",
			actionLabel(a.Label), strings.TrimRight(a.BaseURL, "/"), a.Token))
	}
	return strings.Join(parts, "; ")
}

// actionLabel makes a label safe inside ntfy's comma and semicolon separated action syntax.
func actionLabel(s string) string {
	s = strings.NewReplacer(",", " ", ";", " ", "'", " ", "\"", " ", "\r", " ", "\n", " ").Replace(s)
	out := strings.Join(strings.Fields(s), " ")
	var b strings.Builder
	for _, r := range out {
		if r >= 0x20 && r <= 0x7e {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// headerText makes a title safe for an HTTP header: one line, and RFC 2047 encoded when it is not plain ASCII (ntfy decodes that).
func headerText(s string) string {
	s = strings.Join(strings.Fields(strings.NewReplacer("\r", " ", "\n", " ").Replace(s)), " ")
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return mime.BEncoding.Encode("UTF-8", s)
		}
	}
	return s
}

// plainTags keeps the tags ntfy can carry in a header: plain ASCII without commas or spaces.
func plainTags(tags []string) []string {
	var out []string
	for _, t := range tags {
		t = strings.TrimSpace(t)
		ok := t != ""
		for _, r := range t {
			if r <= 0x20 || r > 0x7e || r == ',' {
				ok = false
			}
		}
		if ok {
			out = append(out, t)
		}
	}
	return out
}

// Sink is an in-memory notifier for tests, and for the simulator M4 builds: it records every message and never touches the network.
type Sink struct {
	mu      sync.Mutex
	records []Delivery
	fail    map[string]error
}

// Delivery is one message a Sink took.
type Delivery struct {
	Notifier string
	Endpoint string
	Message  Message // with Rendered: the actions as the notifier was given them
}

// NewSink makes an empty Sink.
func NewSink() *Sink { return &Sink{fail: map[string]error{}} }

// Fail makes the named endpoint (or "*" for every one) of a sink adapter answer with err; nil restores it.
func (s *Sink) Fail(endpoint string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.fail, endpoint)
		return
	}
	s.fail[endpoint] = err
}

// Adapter returns an Adapter that records into s under the notifier's name.
func (s *Sink) Adapter(notifier string) Adapter { return sinkAdapter{s: s, name: notifier} }

// Deliveries is a copy of what was recorded.
func (s *Sink) Deliveries() []Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Delivery(nil), s.records...)
}

type sinkAdapter struct {
	s    *Sink
	name string
}

func (a sinkAdapter) Send(_ context.Context, endpoint, _ string, m Message) error {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	if err := a.s.fail[endpoint]; err != nil {
		return err
	}
	if err := a.s.fail["*"]; err != nil {
		return err
	}
	a.s.records = append(a.s.records, Delivery{Notifier: a.name, Endpoint: endpoint, Message: m})
	return nil
}

const attemptTimeout = 10 * time.Second
