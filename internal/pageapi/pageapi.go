// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package pageapi is the status page's /messages (rootiest-hub): what a message is on the wire, which hosts run a copy of the page, and the calls that post and withdraw
// one message on one copy. internal/statuspage (`hermes status`, docs/status-messages.md) and the app notifier of internal/notify both use it, so the two cannot disagree
// about what a page takes.
package pageapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Message is one message, as the page's /messages takes and lists it.
type Message struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	To       []string  `json:"to"`
	Severity string    `json:"severity"`
	// Title, when set, is shown in place of the severity's name, and Link is a page the message opens. A page older than them refuses a message that has either, so they are
	// left out when empty.
	Title   string `json:"title,omitempty"`
	Text    string `json:"text"`
	Link    string `json:"link,omitempty"`
	By      string `json:"by,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
	// Wake asks a page to wake the Android apps when it first takes the message. A page never lists it, so a copy of a listed message wakes no one.
	Wake bool `json:"wake,omitempty"`
	// Until, when set, is when the pages withdraw the message by themselves, each on its own, so it goes on time even if no Hermes host is up then.
	Until time.Time `json:"until,omitzero"`
}

// Page is one running copy of the status page.
type Page struct {
	Host string
	URL  string
}

// PagesOf lists the manifest's status pages, by each host's tailnet address (the page's /messages is on its tailnet listener alone).
func PagesOf(m *manifest.Manifest) []Page {
	if m.StatusPage == nil {
		return nil
	}
	var out []Page
	for _, h := range m.StatusPage.Hosts {
		out = append(out, Page{Host: h, URL: fmt.Sprintf("http://%s:%d", m.Hosts[h].Tailnet, m.StatusPage.ListenPort())})
	}
	return out
}

// Request makes one call to base with the token and returns the status and body. A status of 400 or more that is not allowed by ok is an error carrying the answer's own
// words.
func Request(ctx context.Context, hc *http.Client, base, token, method, path string, body any, ok ...int) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode >= 400 && !slices.Contains(ok, resp.StatusCode) {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			return resp.StatusCode, out, errors.New(e.Error)
		}
		return resp.StatusCode, out, fmt.Errorf("answered %d", resp.StatusCode)
	}
	return resp.StatusCode, out, nil
}

// Post puts a message on the page at base. A page that already has one with its id answers as if it had just taken it, and changes nothing.
func Post(ctx context.Context, hc *http.Client, base, token string, m Message) error {
	_, _, err := Request(ctx, hc, base, token, http.MethodPost, "/messages", m)
	return err
}

// Delete withdraws a message from the page at base. found is false when the page never had it, which is no error.
func Delete(ctx context.Context, hc *http.Client, base, token, id string) (found bool, err error) {
	code, _, err := Request(ctx, hc, base, token, http.MethodDelete, "/messages/"+url.PathEscape(id), nil, http.StatusNotFound)
	return err == nil && code != http.StatusNotFound, err
}
