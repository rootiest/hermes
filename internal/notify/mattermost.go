// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// MattermostAdapter posts to a Mattermost incoming webhook: the endpoint is the server's URL and the secret is the webhook's id, so the URL
// <endpoint>/hooks/<id> is built here and never stored.
type MattermostAdapter struct {
	Client *http.Client
	// Buttons shows actions as interactive buttons (the notifier names the host its server runs on and who may press, manifest.Notifier.MattermostButtons);
	// without it each action is a markdown link to its confirmation page.
	Buttons bool
}

// mattermostColors is the stripe of the message by severity.
var mattermostColors = map[string]string{
	manifest.SeverityInfo:     "#9ca3af",
	manifest.SeverityNotice:   "#3b82f6",
	manifest.SeverityWarn:     "#f59e0b",
	manifest.SeverityCritical: "#dc2626",
}

type mmPayload struct {
	Text        string         `json:"text,omitempty"`
	Attachments []mmAttachment `json:"attachments,omitempty"`
}

type mmAttachment struct {
	Fallback string     `json:"fallback"`
	Color    string     `json:"color,omitempty"`
	Title    string     `json:"title,omitempty"`
	Text     string     `json:"text,omitempty"`
	Footer   string     `json:"footer,omitempty"`
	Actions  []mmAction `json:"actions,omitempty"`
}

// mmAction is an interactive button: pressing it makes the Mattermost server POST the context to the URL, so the token is carried in the context.
type mmAction struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Integration mmIntegration `json:"integration"`
}

type mmIntegration struct {
	URL     string            `json:"url"`
	Context map[string]string `json:"context"`
}

// Send posts m. The message is one attachment with a stripe in the severity's colour and a footer naming the source and the severity, so a channel shows
// at a glance how bad it is and who said it; the fallback text is what a notification preview shows.
func (a *MattermostAdapter) Send(ctx context.Context, endpoint, secret string, m Message) error {
	base := strings.TrimRight(endpoint, "/")
	if base == "" {
		return errors.New("mattermost: no endpoint")
	}
	if secret == "" {
		return errors.New("mattermost: no webhook id (the notifier's secret)")
	}
	fallback := m.Body
	switch {
	case m.Title != "" && m.Body != "":
		fallback = m.Title + ": " + m.Body
	case m.Body == "":
		fallback = m.Title
	}
	att := mmAttachment{Fallback: fallback, Color: mattermostColors[m.Severity], Title: m.Title, Text: m.Body, Footer: footer(m)}
	var links []string
	for i, r := range m.Rendered {
		if !a.Buttons {
			links = append(links, "["+r.Label+"]("+r.Confirm+")")
			continue
		}
		// the context comes back with the press: the token, and the post as it was, so the answer can replace it without its buttons
		att.Actions = append(att.Actions, mmAction{ID: fmt.Sprintf("act%d", i+1), Name: r.Label,
			Integration: mmIntegration{URL: strings.TrimRight(r.BaseURL, "/") + "/v1/act/mattermost", Context: map[string]string{
				"token": r.Token, "title": att.Title, "text": att.Text, "color": att.Color, "footer": att.Footer}}})
	}
	if len(links) > 0 {
		att.Text = strings.TrimSpace(att.Text + "\n\n" + strings.Join(links, " · "))
	}
	raw, err := json.Marshal(mmPayload{Attachments: []mmAttachment{att}})
	if err != nil {
		return fmt.Errorf("mattermost: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/hooks/"+secret, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("mattermost: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	hc := a.Client
	if hc == nil {
		hc = &http.Client{Timeout: attemptTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("mattermost %s: %w", base, err) // the engine redacts the webhook id, which a transport error carries in the URL
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("mattermost %s: %s: %s", base, resp.Status, strings.TrimSpace(string(b)))
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// footer names the source (when there is one) and the severity.
func footer(m Message) string {
	if m.Source == "" {
		return m.Severity
	}
	return m.Source + " · " + m.Severity
}
