// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notices

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	maxMails  = 100       // read at a time, newest first
	maxMail   = 256 << 10 // of one message's text
	maxAnswer = 32 << 20
	mailCap   = "urn:ietf:params:jmap:mail"
)

// Mailbox is a mailbox read over JMAP (RFC 8620, 8621). It only reads.
type Mailbox struct {
	URL            string // of the mail server, https://mail.example
	User, Password string
	Client         *http.Client
}

// Read gives the messages from any of the domains that came in since then, wherever they were filed, newest first.
func (b Mailbox) Read(ctx context.Context, domains []string, since time.Time) ([]Mail, error) {
	if len(domains) == 0 {
		return nil, nil
	}
	var session struct {
		APIURL  string            `json:"apiUrl"`
		Primary map[string]string `json:"primaryAccounts"`
	}
	base, err := url.Parse(b.URL)
	if err != nil {
		return nil, err
	}
	if err := b.call(ctx, http.MethodGet, base.JoinPath("/jmap/session"), nil, &session); err != nil {
		return nil, err
	}
	api, err := base.Parse(session.APIURL)
	if err != nil || api.Host != base.Host || api.Scheme != base.Scheme {
		return nil, errors.New("the mail server names another address for its API") // the password goes nowhere else
	}
	account := session.Primary[mailCap]
	if account == "" {
		return nil, errors.New("the account has no mail")
	}
	var from []any
	for _, d := range domains {
		from = append(from, map[string]any{"from": d})
	}
	filter := map[string]any{"operator": "AND", "conditions": []any{
		map[string]any{"after": since.UTC().Format(time.RFC3339)}, map[string]any{"operator": "OR", "conditions": from}}}
	req := map[string]any{"using": []string{"urn:ietf:params:jmap:core", mailCap}, "methodCalls": []any{
		[]any{"Email/query", map[string]any{"accountId": account, "filter": filter, "limit": maxMails,
			"sort": []any{map[string]any{"property": "receivedAt", "isAscending": false}}}, "q"},
		[]any{"Email/get", map[string]any{"accountId": account, "#ids": map[string]any{"resultOf": "q", "name": "Email/query", "path": "/ids"},
			"properties":          []string{"messageId", "from", "subject", "receivedAt", "headers", "htmlBody", "bodyValues"},
			"fetchHTMLBodyValues": true, "maxBodyValueBytes": maxMail}, "g"}}}
	var answer struct {
		Responses [][]json.RawMessage `json:"methodResponses"`
	}
	if err := b.call(ctx, http.MethodPost, api, req, &answer); err != nil {
		return nil, err
	}
	for _, r := range answer.Responses {
		if len(r) != 3 {
			continue
		}
		var name string
		_ = json.Unmarshal(r[0], &name)
		switch name {
		case "error":
			var e struct{ Type string }
			_ = json.Unmarshal(r[1], &e)
			return nil, fmt.Errorf("the mail server refused: %s", e.Type)
		case "Email/get":
			return mails(r[1])
		}
	}
	return nil, errors.New("the mail server's answer has no messages in it")
}

func mails(raw json.RawMessage) ([]Mail, error) {
	var got struct {
		List *[]struct {
			MessageID  []string `json:"messageId"`
			From       []struct{ Email string }
			Subject    string
			ReceivedAt time.Time
			Headers    []Header
			HTMLBody   []struct{ PartID string }
			BodyValues map[string]struct{ Value string }
		}
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		return nil, fmt.Errorf("reading the messages: %w", err)
	}
	if got.List == nil {
		return nil, errors.New("the mail server's answer has no list of messages")
	}
	var out []Mail
	for _, g := range *got.List {
		m := Mail{Subject: g.Subject, Received: g.ReceivedAt, Headers: g.Headers}
		if len(g.MessageID) == 1 {
			m.MessageID = g.MessageID[0]
		}
		for _, f := range g.From {
			m.From = append(m.From, f.Email)
		}
		var body []string
		for _, p := range g.HTMLBody {
			body = append(body, g.BodyValues[p.PartID].Value)
		}
		m.Body = strings.Join(body, "\n")
		out = append(out, m)
	}
	return out, nil
}

func (b Mailbox) call(ctx context.Context, method string, u *url.URL, body, into any) error {
	var r io.Reader
	if body != nil {
		j, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(j)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), r)
	if err != nil {
		return err
	}
	req.SetBasicAuth(b.User, b.Password)
	req.Header.Set("Content-Type", "application/json")
	c := *b.Client
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if req.URL.Host != u.Host || req.URL.Scheme != u.Scheme {
			return errors.New("the mail server points to another address")
		}
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the mail server answered %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(into); err != nil {
		return fmt.Errorf("reading the mail server's answer: %w", err)
	}
	return nil
}
