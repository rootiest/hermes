// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notices

import (
	"regexp"
	"slices"
	"strings"
	"time"
)

// Mail is an email as the mailbox gives it.
type Mail struct {
	MessageID string
	From      []string // the addresses in From
	Subject   string
	Received  time.Time
	Body      string   // text, or HTML
	Headers   []Header // all of them, the topmost first
}

// Header is one header of an email, unfolded or not.
type Header struct{ Name, Value string }

// passRE is one signature that our mail server found good, as it writes them. It is matched against whole results, so nothing a sender chose can pass for one.
var passRE = regexp.MustCompile(`^dkim=pass header\.d=([A-Za-z0-9.-]+)(?: header\.[a-z]+=[^\s;]+)*$`)

// results is what our mail server found when it took the message in: the Authentication-Results it put above everything the message came with. A message without
// one (an account of the same server sent it) gives nothing, whatever such a header further down claims.
func (m Mail) results(server string) string {
	received := false
	for _, h := range m.Headers {
		switch strings.ToLower(h.Name) {
		case "return-path", "delivered-to", "x-spam-status":
			if received {
				return ""
			}
		case "received":
			if received {
				return ""
			}
			received = true
		case "authentication-results":
			by, found, _ := strings.Cut(oneLine(h.Value), ";")
			if !received || strings.TrimSpace(by) != server {
				return ""
			}
			return found
		default:
			return ""
		}
	}
	return ""
}

// Sender is the domain a message is really from: the one in its From, when server says that domain signed it. Empty: not known.
func (m Mail) Sender(server string) string {
	if len(m.From) != 1 {
		return ""
	}
	_, domain, ok := strings.Cut(m.From[0], "@")
	if !ok || strings.Contains(domain, "@") {
		return ""
	}
	for p := range strings.SplitSeq(m.results(server), ";") {
		p = strings.TrimSpace(p)
		if !strings.HasPrefix(p, "dkim=") {
			break // the signatures come first; what follows quotes names the sender chose
		}
		if g := passRE.FindStringSubmatch(p); g != nil && strings.EqualFold(g[1], domain) {
			return strings.ToLower(domain)
		}
	}
	return ""
}

var (
	greetingRE = regexp.MustCompile(`(?i)^(?:hello|hi|dear)\b[^\n]{0,60},\n`)
	hiddenRE   = regexp.MustCompile(`(?is)<(?:style|script|head|title)\b.*?</(?:style|script|head|title)>|<!--.*?-->`)
)

// Entry is the message as a notice.
func (m Mail) Entry() Entry {
	text := plain(hiddenRE.ReplaceAllString(m.Body, ""))
	return Entry{ID: "mail:" + m.MessageID, Title: oneLine(m.Subject), Updated: m.Received, Text: greetingRE.ReplaceAllString(text, ""), Mail: true}
}

// FromMail sorts the messages out by provider: senders are each provider's domains. doubtful counts the ones that claim to be from a provider and are not proven
// to be; they are left out.
func FromMail(ms []Mail, server string, senders map[string][]string) (by map[string][]Entry, doubtful int) {
	by = map[string][]Entry{}
	for _, m := range ms {
		from := ""
		if len(m.From) > 0 {
			_, from, _ = strings.Cut(strings.ToLower(m.From[0]), "@")
		}
		for p, domains := range senders {
			if !slices.Contains(domains, from) {
				continue
			}
			if m.Sender(server) == "" || m.MessageID == "" {
				doubtful++
				continue
			}
			by[p] = append(by[p], m.Entry())
		}
	}
	return by, doubtful
}
