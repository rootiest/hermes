// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sync/atomic"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notices"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
)

// providerNoticeSend sends a provider notice through this host's notification engine; the daemon sets it once the engine is up, and a run by hand its own.
var providerNoticeSend atomic.Pointer[func(ctx context.Context, severity, title, body, link string) error]

// providerNoticeSender sends with a notification engine. NoHold: this host's maintenance window is about its own work, not another server's provider.
func providerNoticeSender(e *notify.Engine, self string) func(ctx context.Context, severity, title, body, link string) error {
	return func(ctx context.Context, severity, title, body, link string) error {
		m := notify.Message{Source: self + "/provider-notices", Severity: severity, Title: title, Body: body, NoDedupe: true, NoHold: true}
		if link != "" {
			m.Link, m.LinkLabel = link, "The provider's notice"
		}
		rc, err := e.Send(ctx, m)
		if err == nil && rc.Status != state.NotifyDelivered && rc.Status != state.NotifyQueued {
			err = fmt.Errorf("not delivered (%s): %s", rc.Status, rc.Error)
		}
		return err
	}
}

// maxFeed bounds a feed once unpacked. RackNerd's, with every incident since 2020, is 4.5 MB (0.3 MB on the wire).
const maxFeed = 32 << 20

// newProviderNotices is the watch on the providers' maintenance feeds (docs/provider-notices.md).
func newProviderNotices(m *manifest.Manifest, self string, on func() bool, readOnly bool, db *state.DB, logf func(string, ...any)) (*tasks.ProviderNotices, error) {
	n := m.ProviderNotices
	if n == nil {
		return nil, errors.New("the provider-notices task needs the manifest's provider_notices section")
	}
	loc := time.UTC
	if n.TimeZone != "" {
		var err error
		if loc, err = time.LoadLocation(n.TimeZone); err != nil {
			return nil, err
		}
	}
	t := &tasks.ProviderNotices{Hosts: map[string][]notices.Host{}, Nickname: func(h string) string { return nicknameOf(m, h) }, Zone: loc, On: on, ReadOnly: readOnly, State: db, Logf: logf}
	for _, id := range tasks.SortedProviders(n.Providers) {
		p, err := noticeProvider(id, n.Providers[id])
		if err != nil {
			return nil, err
		}
		t.Providers = append(t.Providers, p)
	}
	for h, hh := range m.Hosts {
		if p := hh.Provider; p != nil {
			t.Hosts[p.Name] = append(t.Hosts[p.Name], notices.Host{Name: h, Location: p.Location, Node: p.Node})
		}
	}
	if i := slices.Index(n.Hosts, self); i > 0 {
		t.Before = n.Hosts[:i]
	}
	for _, h := range n.Hosts {
		if h != self {
			t.Others = append(t.Others, h)
		}
	}
	feeds, peers := &http.Client{Timeout: time.Minute}, &http.Client{Timeout: 15 * time.Second}
	t.Fetch = func(ctx context.Context, provider string) ([]byte, error) {
		return fetchFeed(ctx, feeds, n.Providers[provider].Feed)
	}
	if b := n.Mailbox; b != nil {
		t.Mail = func(ctx context.Context, since time.Time) (map[string][]notices.Entry, int, error) {
			home, _ := os.UserHomeDir()
			secrets, err := loadHostSecrets("", m.Hosts[self], home)
			if err != nil {
				return nil, 0, err
			}
			password, err := statusSecret(secrets, b.Secret)
			if err != nil {
				return nil, 0, err
			}
			return readProviderMail(ctx, feeds, n, password, since)
		}
	}
	t.Ask = func(ctx context.Context, h string) (*tasks.NoticesState, error) {
		return askProviderNotices(ctx, peers, peerBase(m.Hosts[h]))
	}
	t.Send = func(ctx context.Context, severity, title, body, link string) error {
		f := providerNoticeSend.Load()
		if f == nil {
			return errors.New("this host has no notification engine")
		}
		return (*f)(ctx, severity, title, body, link)
	}
	t.Post = func(ctx context.Context, text string, until time.Time) (string, error) {
		if m.StatusPage == nil {
			return "", nil
		}
		by, err := providerNoticer(m, self)
		if err != nil {
			return "", err
		}
		now := time.Now().UTC()
		if latest := now.Add(statuspage.MaxRelayUntil - time.Hour); until.After(latest) {
			until = latest
		}
		msg := statuspage.Message{ID: statuspage.NoticeID(self), At: now, To: []string{"signed-in"}, Severity: manifest.SeverityNotice, Text: text, Until: until.UTC()}
		if res := by.PostNotice(ctx, msg); !res.Some {
			return "", errors.New(res.Text)
		}
		return msg.ID, nil
	}
	t.Withdraw = func(ctx context.Context, id string) error {
		by, err := providerNoticer(m, self)
		if err != nil {
			return err
		}
		if res := by.WithdrawNotice(ctx, id); !res.OK {
			return errors.New(res.Text)
		}
		return nil
	}
	return t, nil
}

func noticeProvider(id string, p manifest.NoticeProvider) (notices.Provider, error) {
	out := notices.Provider{ID: id, Name: p.Name, Locations: map[string]*regexp.Regexp{}}
	var err error
	compile := func(s string) *regexp.Regexp {
		if s == "" || err != nil {
			return nil
		}
		var re *regexp.Regexp
		if re, err = regexp.Compile(s); err != nil {
			err = fmt.Errorf("provider_notices.providers.%s: %w", id, err)
		}
		return re
	}
	out.Match, out.Ignore, out.Node = compile(p.Match), compile(p.Ignore), compile(p.Node)
	for l, s := range p.Locations {
		out.Locations[l] = compile(s)
	}
	return out, err
}

// providerNoticer is who puts a notice on the status page for this host, found from the manifest the daemon already has.
func providerNoticer(m *manifest.Manifest, self string) (statuspage.Noticer, error) {
	home, _ := os.UserHomeDir()
	if n, err := (statusRelayer{m: m, self: self, home: home}).Noticer(); err == nil {
		return n, nil
	}
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		return nil, errors.New("this host has neither the status page token nor a host key to ask a host running the page")
	}
	return &statuspage.Relay{Hosts: statusHostsOf(m), Sign: hostSigner(k, self)}, nil
}

// readProviderMail reads the emails the providers sent to the manifest's mailbox.
func readProviderMail(ctx context.Context, client *http.Client, n *manifest.ProviderNotices, password string, since time.Time) (map[string][]notices.Entry, int, error) {
	senders, domains := map[string][]string{}, []string{}
	for id, p := range n.Providers {
		senders[id] = p.MailFrom
		domains = append(domains, p.MailFrom...)
	}
	slices.Sort(domains)
	ms, err := notices.Mailbox{URL: n.Mailbox.URL, User: n.Mailbox.User, Password: password, Client: client}.Read(ctx, slices.Compact(domains), since)
	if err != nil {
		return nil, 0, err
	}
	by, doubtful := notices.FromMail(ms, n.Mailbox.Server, senders)
	return by, doubtful, nil
}

func fetchFeed(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hermes feed reader")
	return readAnswer(client, req, maxFeed)
}

func askProviderNotices(ctx context.Context, client *http.Client, base string) (*tasks.NoticesState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/provider-notices", nil)
	if err != nil {
		return nil, err
	}
	b, err := readAnswer(client, req, 4<<20)
	if err != nil {
		return nil, err
	}
	var st tasks.NoticesState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("reading its answer: %w", err)
	}
	return &st, nil
}

func readAnswer(client *http.Client, req *http.Request, most int64) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("it answered %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, most+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > most {
		return nil, fmt.Errorf("the answer is longer than %d MB", most>>20)
	}
	return b, nil
}

// localProviderNotices is what this host's own watcher knows.
func localProviderNotices(ctx context.Context) (*tasks.NoticesState, error) {
	db, err := state.Open(defaultStatePath())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	st, err := tasks.LoadNotices(ctx, db)
	if err == nil && st == nil {
		st = &tasks.NoticesState{} // not run yet
	}
	return st, err
}

// providerNoticeNow is a sentence for the message about an unclean stop when this host's provider has a notice out for it; empty otherwise. The watchers are asked
// in turn, for a few seconds at most.
func providerNoticeNow(m *manifest.Manifest, self string) string {
	n, p := m.ProviderNotices, m.Hosts[self].Provider
	if n == nil || p == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 8 * time.Second}
	for _, h := range n.Hosts {
		var st *tasks.NoticesState
		var err error
		if h == self {
			st, err = localProviderNotices(ctx)
		} else {
			st, err = askProviderNotices(ctx, client, peerBase(m.Hosts[h]))
		}
		if err != nil {
			log.Printf("hermes: asking %s for the provider's notices: %v", h, err)
			continue
		}
		if c := st.CurrentNotice(self, time.Now()); c != nil {
			s := fmt.Sprintf("\n\n%s has a maintenance notice out that can touch this server: %s", n.Providers[p.Name].Name, c.Title)
			if c.Link != "" {
				s += "\n" + c.Link
			}
			return s
		}
	}
	return ""
}
