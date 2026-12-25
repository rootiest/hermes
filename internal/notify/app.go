// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"git.rootiest.dev/rootiest/hermes/internal/pageapi"
)

const (
	// appFor is how long a message that says no end stays on the status page: it is a notification, not a post to keep there.
	appFor = 24 * time.Hour
	// probeFor is how long the message of `hermes notify check --send` stays there.
	probeFor = 5 * time.Minute

	maxAppTitle = 120 // what a page takes, in characters
	maxAppText  = 500
)

// AppAdapter puts a message on the status page (rootiest-hub), which wakes the Rootiest Status app of everyone it is for: the app fetches it from the page and shows it as
// a notification. An endpoint is one copy of the page, by its tailnet address; the secret is the page's token. Every copy keeps its own messages, so the engine sends to
// all of them. A message carries its link but no buttons.
type AppAdapter struct {
	To     []string // the audience: groups the page's catalog names, or public or signed-in
	Client *http.Client
	At     time.Time // when the message is sent: one time, so that every page holds the same message
}

// Send posts m to one page. A page that has it already takes it again without a second notification.
func (a *AppAdapter) Send(ctx context.Context, endpoint, secret string, m Message) error {
	return pageapi.Post(ctx, a.client(), endpoint, secret, a.message(m))
}

// Withdraw takes a message back from one page, and with it the notification the app shows. A page that never had it is no error.
func (a *AppAdapter) Withdraw(ctx context.Context, endpoint, secret, id string) error {
	_, err := pageapi.Delete(ctx, a.client(), endpoint, secret, pageID(id))
	return err
}

func (a *AppAdapter) client() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return &http.Client{Timeout: attemptTimeout}
}

// message is m as a page takes it: its title and its body each on one line, cut to what fits, without the line that is only the link, which the page shows by itself.
func (a *AppAdapter) message(m Message) pageapi.Message {
	at := a.At
	if at.IsZero() {
		at = time.Now()
	}
	at = at.UTC().Truncate(time.Second) // the pages keep whole seconds
	until := m.Until.UTC().Truncate(time.Second)
	if m.Until.IsZero() {
		until = at.Add(appFor)
	}
	title, text := plainLine(m.Title), plainLine(bodyWithoutLink(m))
	if text == "" {
		text = title
	}
	if text == "" { // the body was only the link, and a page takes no message without a text
		text = linkLabel(m)
	}
	return pageapi.Message{ID: pageID(m.ID), At: at, To: a.To, Severity: m.Severity, Title: cut(title, maxAppTitle), Text: cut(text, maxAppText), Link: m.Link, By: m.Source, Wake: true, Until: until}
}

// pageIDRE is the id a page takes.
var pageIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// pageID is a message's id on the page: its own, or, when a page would refuse that, one made from it, the same every time, so a repeat is still recognised and a withdrawal
// finds it.
func pageID(id string) string {
	if pageIDRE.MatchString(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "hermes-" + hex.EncodeToString(sum[:16])
}

// plainLine is s on one line, with no control characters.
func plainLine(s string) string {
	return oneLine(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s))
}

// cut shortens s to n characters, the last one an ellipsis when something was left out.
func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimRight(string(r[:n-1]), " ") + "…"
}

// onEach runs f on every endpoint at once and returns the errors in the endpoints' order.
func onEach(endpoints []string, f func(endpoint string) error) []error {
	errs := make([]error, len(endpoints))
	var wg sync.WaitGroup
	for i, ep := range endpoints {
		wg.Go(func() { errs[i] = f(ep) })
	}
	wg.Wait()
	return errs
}
