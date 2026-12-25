// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// drainBatch is the most queued messages one drain tries: a long outage leaves many, and each try can take a while.
const drainBatch = 20

// backoff is how long to wait before try number n+1 of a queued message: 5 s, doubling, at most 5 min.
func backoff(retries int) time.Duration {
	d := 5 * time.Second
	for i := 0; i < retries && d < 5*time.Minute; i++ {
		d *= 2
	}
	return min(d, 5*time.Minute)
}

// Drain tries the queued messages whose time has come, oldest first. A message that has waited past its expiry is dropped (and counted in Problems); one that
// still cannot be sent waits longer. It returns how many it delivered.
func (e *Engine) Drain(ctx context.Context) (int, error) {
	if e.Store == nil {
		return 0, nil
	}
	e.drainMu.Lock()
	defer e.drainMu.Unlock()
	due, err := e.Store.DueOutbox(ctx, e.now(), drainBatch)
	if err != nil {
		return 0, err
	}
	delivered := 0
	for _, row := range due {
		if ctx.Err() != nil {
			break
		}
		if !row.Expires.IsZero() && !e.now().Before(row.Expires) { // the time by now: the rows before this one can have taken minutes
			if _, err := e.Store.UpdateOutbox(ctx, row.ID, state.NotifyExpired, time.Time{}, row.Retries, row.LastError, nil); err != nil {
				return delivered, err
			}
			continue
		}
		sev, _ := severityOf(row.Severity)
		_, route, rerr := e.resolveRoute(e.storedRoute(row.Route), sev)
		var attempts []state.NotifyAttempt
		var ok bool
		lastErr := ""
		if rerr != nil {
			lastErr = rerr.Error() // the route was removed from the manifest: say so, and wait, instead of trying again at once
		} else {
			var actions []Action
			if row.ActionsJSON != "" && row.ActionsJSON != "[]" {
				_ = json.Unmarshal([]byte(row.ActionsJSON), &actions)
			}
			var ev storedEvent
			if row.EventJSON != "" {
				_ = json.Unmarshal([]byte(row.EventJSON), &ev)
			}
			m := Message{Actions: actions, Event: ev.Event, Data: ev.Data, Link: ev.Link, LinkLabel: ev.LinkLabel, Until: ev.Until, ID: row.OriginID, Source: row.Source, Severity: row.Severity, Route: e.storedRoute(row.Route), Key: row.Key, Title: row.Title, Body: row.Body, Tags: row.Tags, NoDedupe: true}
			tctx, cancel := context.WithTimeout(ctx, e.sendTimeout())
			attempts, ok, lastErr = e.attempt(tctx, m, route)
			cancel()
		}
		retries := row.Retries + 1
		if ok {
			if _, err := e.Store.UpdateOutbox(ctx, row.ID, state.NotifyDelivered, time.Time{}, retries, lastErr, attempts); err != nil {
				return delivered, err
			}
			delivered++
			continue
		}
		if _, err := e.Store.UpdateOutbox(ctx, row.ID, state.NotifyQueued, e.now().Add(backoff(retries)), retries, lastErr, attempts); err != nil {
			return delivered, err
		}
	}
	return delivered, nil
}

func (e *Engine) sendTimeout() time.Duration {
	if e.Timeout > 0 {
		return e.Timeout
	}
	return DefaultTimeout
}

// RunOutbox drains the outbox every interval (5 s by default) until ctx ends.
func (e *Engine) RunOutbox(ctx context.Context, interval time.Duration, logf func(string, ...any)) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := e.Drain(ctx); err != nil && ctx.Err() == nil && logf != nil {
				logf("hermes: notify outbox: %v", err)
			} else if n > 0 && logf != nil {
				logf("hermes: notify outbox: delivered %d queued notification(s)", n)
			}
		}
	}
}

// Problems are the lines /problems shows about notifications: messages that have waited past the alert time without being sent, and messages dropped
// undelivered in the last day (an alert that was lost is something to know about even after the outage is over).
func (e *Engine) Problems(ctx context.Context) []string {
	if e == nil || e.Store == nil {
		return nil
	}
	now := e.now()
	var out []string
	alert := e.AlertAfter
	if alert <= 0 {
		alert = DefaultAlertAfter
	}
	if st, err := e.Store.StaleOutbox(ctx, now.Add(-alert)); err == nil && st.Count > 0 {
		line := fmt.Sprintf("notify: %d notification(s) undelivered for over %s (the oldest since %s, %d retries)", st.Count, ago(alert), st.Oldest.UTC().Format("2006-01-02 15:04 UTC"), st.MaxRetries)
		if st.LastError != "" {
			line += ": " + st.LastError
		}
		out = append(out, line)
	}
	if n, err := e.Store.CountExpiredSince(ctx, now.Add(-24*time.Hour)); err == nil && n > 0 {
		out = append(out, fmt.Sprintf("notify: %d notification(s) expired undelivered in the last 24 h", n))
	}
	return out
}

// ago says a duration in a few words.
func ago(d time.Duration) string {
	switch {
	case d < 90*time.Minute:
		return fmt.Sprintf("%d min", int(d.Round(time.Minute).Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Round(time.Hour).Hours()))
	}
	return fmt.Sprintf("%d d", int(d.Hours())/24)
}

// storedRoute turns the route name a message was logged under back into what resolveRoute takes: "default" is the name given to the route over every
// notifier when the manifest has no routes, not a route the manifest declares.
func (e *Engine) storedRoute(name string) string {
	if name == defaultRoute {
		if _, ok := e.policy.Routes[defaultRoute]; !ok {
			return ""
		}
	}
	return name
}
