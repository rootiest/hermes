// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
)

// collectHistory is this host's history for GET /v1/history (docs/digest.md). A host without a state database has none: it is not created here.
func collectHistory(ctx context.Context, path, self string, since, now time.Time, problems func(context.Context) []string) (*digest.History, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("this host has no state database")
		}
		return nil, err
	}
	db, err := state.Open(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	h, err := digest.Collect(ctx, db, self, since, now, problems)
	markStanding(h)
	return h, err
}

// standingAlerts says of warnings that are told once, by title, whether they hold now; the standby watch sets it.
var standingAlerts atomic.Pointer[func() map[string]bool]

// markStanding marks the warnings of a history that no longer hold as fixed, and adds one that still holds but was told before the window to what is
// wrong now: it is not told again.
func markStanding(h *digest.History) {
	p := standingAlerts.Load()
	if h == nil || p == nil {
		return
	}
	holds := (*p)()
	told := map[string]bool{}
	for i, n := range h.Notifications {
		if now, known := holds[n.Title]; known {
			told[n.Title] = true
			h.Notifications[i].Fixed = !now
		}
	}
	var open []string
	for title, now := range holds {
		if now && !told[title] {
			open = append(open, title)
		}
	}
	sort.Strings(open)
	h.Problems = append(h.Problems, open...)
}

// historyProblems is what /problems says on this host, once the heartbeat pages are up: the history this host gives (to others, and to its own
// digest) carries it.
var historyProblems atomic.Pointer[func(context.Context) []string]

func currentProblems() func(context.Context) []string {
	if p := historyProblems.Load(); p != nil {
		return *p
	}
	return nil
}

// digestSender sends the digest's messages with a notification engine.
func digestSender(e *notify.Engine, self string) func(ctx context.Context, route, severity, title, body, key string, data map[string]string) error {
	return func(ctx context.Context, route, severity, title, body, key string, data map[string]string) error {
		msg := notify.Message{Source: self + "/digest", Route: route, Severity: severity, Title: title, Body: body, Key: key, NoDedupe: true}
		if len(data) > 0 {
			msg.Event, msg.Data = "digest.weekly", data
		}
		rc, err := e.Send(ctx, msg)
		if err == nil && rc.Status != state.NotifyDelivered && rc.Status != state.NotifyQueued {
			err = fmt.Errorf("not delivered (%s): %s", rc.Status, rc.Error)
		}
		return err
	}
}

// taskRouteSend sends a message on a named route through this host's notification engine; the daemon sets it once the engine is up, and a digest
// run by hand with an engine of its own (nil: the digest cannot be sent, and its run says so).
var taskRouteSend atomic.Pointer[func(ctx context.Context, route, severity, title, body, key string, data map[string]string) error]

// newFleetDigest is the witness's weekly fleet digest (docs/digest.md): it asks each host for its history over the API, and itself directly. On the
// command line (no local view) it is the digest on demand, and asks this host's daemon like any other: only the daemon knows what is wrong now.
func newFleetDigest(m *manifest.Manifest, self string, local func() *catalog.View, db *state.DB, logf func(string, ...any)) *tasks.FleetDigest {
	hosts := make([]string, 0, len(m.Hosts))
	for h, hh := range m.Hosts {
		if h == self || hh.ServesAPI() { // its history is asked for over the API
			hosts = append(hosts, h)
		}
	}
	sort.Strings(hosts)
	client := &http.Client{Timeout: 30 * time.Second}
	return &tasks.FleetDigest{
		Hosts: hosts, State: db, Logf: logf, OnDemand: local == nil,
		Fetch: func(ctx context.Context, host string, since time.Time) (*digest.History, error) {
			if host == self && local != nil {
				h, err := digest.Collect(ctx, db, self, since, time.Now(), currentProblems())
				markStanding(h)
				return h, err
			}
			return fetchHistory(ctx, client, "http://"+net.JoinHostPort(m.Hosts[host].Tailnet, strconv.Itoa(api.DefaultPort)), since)
		},
		Findings: func(ctx context.Context) (updates, icons []digest.Finding) {
			for _, e := range newFleet(m, self, local).Collect(ctx) {
				if e.View == nil {
					continue
				}
				for _, d := range e.View.Drift {
					f := digest.Finding{Host: e.Name, Service: d.Service, Code: d.Code, Message: d.Message}
					switch {
					case d.Code == "update-available":
						updates = append(updates, f)
					case tasks.IconNeedsAttention(d.Code):
						icons = append(icons, f)
					}
				}
			}
			return updates, icons
		},
		Send: func(ctx context.Context, route, severity, title, body, key string, data map[string]string) error {
			s := taskRouteSend.Load()
			if s == nil {
				return errors.New("this host's notification engine is not running")
			}
			return (*s)(ctx, route, severity, title, body, key, data)
		},
	}
}

// fetchHistory asks one host for its history since a time.
func fetchHistory(ctx context.Context, client *http.Client, base string, since time.Time) (*digest.History, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/history?since="+strconv.FormatInt(since.Unix(), 10), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests { // a digest was just made (a plan before its run): once more when the host says
		resp.Body.Close()
		wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(min(max(wait, 1), 10)) * time.Second):
		}
		if resp, err = client.Do(req); err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var h digest.History
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&h); err != nil {
		return nil, fmt.Errorf("an unreadable history: %w", err)
	}
	return &h, nil
}

// digestOn says whether some host runs the weekly digest for real: then the update task tells only what needs a person (docs/digest.md, "The update
// task becomes quiet").
func digestOn(m *manifest.Manifest) bool {
	for _, h := range m.Hosts {
		if mt := h.Maintenance; mt != nil && mt.Digest != nil && mt.Digest.Mode == manifest.ModeOn {
			return true
		}
	}
	return false
}
