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
	"sync"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// MattermostAdapter posts to Mattermost. Without a Channel it posts to an incoming webhook: the endpoint is the server's URL and the secret is the
// webhook's id, so the URL <endpoint>/hooks/<id> is built here and never stored. With a Channel it posts as a bot account through the REST API
// (POST /api/v4/posts), the secret being the bot's access token: the post carries the bot's own name and picture.
type MattermostAdapter struct {
	Client *http.Client
	// Buttons shows actions as interactive buttons (the notifier names the host its server runs on and who may press, manifest.Notifier.MattermostButtons);
	// without it each action is a markdown link to its confirmation page.
	Buttons bool
	// Channel is a channel id or "team/channel-name" (manifest.Notifier.Channel); "" posts to the incoming webhook.
	Channel string
}

// mmChannelIDs remembers the id of each channel given by name, per server URL, so a name is looked up once per process, not at every post.
var mmChannelIDs = struct {
	sync.Mutex
	ids map[string]string
}{ids: map[string]string{}}

// mmPost is a post made through the REST API: the attachment travels in its props, as an incoming webhook's does in the payload.
type mmPost struct {
	ChannelID string         `json:"channel_id"`
	Message   string         `json:"message"`
	Props     map[string]any `json:"props,omitempty"`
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
		if a.Channel != "" {
			return errors.New("mattermost: no bot token (the notifier's secret)")
		}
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
	if a.Channel == "" {
		raw, err := json.Marshal(mmPayload{Attachments: []mmAttachment{att}})
		if err != nil {
			return fmt.Errorf("mattermost: %w", err)
		}
		// the engine redacts the webhook id, which a transport error carries in the URL
		_, err = a.call(ctx, http.MethodPost, base, "/hooks/"+secret, "", raw)
		return err
	}
	channelID, err := a.channelID(ctx, base, secret)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(mmPost{ChannelID: channelID, Props: map[string]any{"attachments": []mmAttachment{att}}})
	if err != nil {
		return fmt.Errorf("mattermost: %w", err)
	}
	_, err = a.call(ctx, http.MethodPost, base, "/api/v4/posts", secret, raw)
	return err
}

// channelID is the id of the adapter's channel: given, or looked up by team and name on this server (once per process) with the bot's token, which
// works only when the bot is a member of the channel.
func (a *MattermostAdapter) channelID(ctx context.Context, base, token string) (string, error) {
	id, team, name, ok := manifest.MattermostChannel(a.Channel)
	if !ok {
		return "", fmt.Errorf("mattermost: %q is not a channel id or team/channel-name", a.Channel)
	}
	if id != "" {
		return id, nil
	}
	key := base + "|" + a.Channel
	mmChannelIDs.Lock()
	id = mmChannelIDs.ids[key]
	mmChannelIDs.Unlock()
	if id != "" {
		return id, nil
	}
	b, err := a.call(ctx, http.MethodGet, base, "/api/v4/teams/name/"+team+"/channels/name/"+name, token, nil)
	if err != nil {
		return "", fmt.Errorf("%w (is the bot a member of %s?)", err, a.Channel)
	}
	var ch struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(b, &ch); err != nil || !manifest.MattermostID(ch.ID) {
		return "", fmt.Errorf("mattermost %s: no channel id for %s in the answer", base, a.Channel)
	}
	mmChannelIDs.Lock()
	mmChannelIDs.ids[key] = ch.ID
	mmChannelIDs.Unlock()
	return ch.ID, nil
}

// call makes one request to the server and returns the start of the answer. token, when given, is sent as the bearer token, never in the URL.
func (a *MattermostAdapter) call(ctx context.Context, method, base, path, token string, body []byte) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return nil, fmt.Errorf("mattermost: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	hc := a.Client
	if hc == nil {
		hc = &http.Client{Timeout: attemptTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mattermost %s: %w", base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("mattermost %s: %s: %s", base, resp.Status, strings.TrimSpace(string(b)))
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return b, nil
}

// footer names the source (when there is one) and the severity.
func footer(m Message) string {
	if m.Source == "" {
		return m.Severity
	}
	return m.Source + " · " + m.Severity
}
