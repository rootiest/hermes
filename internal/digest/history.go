// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package digest is the weekly fleet digest (docs/digest.md): what each host shares of its week (History, served at GET /v1/history) and, built on
// it, the message the witness sends.
package digest

import (
	"context"
	"encoding/json"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// MaxWindow is how far back a host answers: what it keeps of its notifications (notify.HistoryAge).
const MaxWindow = 14 * 24 * time.Hour

// maxNoteBody keeps a message's text short in a history: the digest shows titles, and a body is only a hint.
const maxNoteBody = 300

// ItemsTask is the task whose runs are reported with their items, whether they ended ok or not.
const ItemsTask = "update"

// FailoverKinds are the failover events a digest reads: a request to the owner, a move, and drill mode opening or ending (which says which of the
// others were a drill). The routine checks, log lines and markers are left out.
var FailoverKinds = map[string]bool{"ask": true, "promote": true, "failback": true, "drill": true}

// History is what one host recorded in a window: what GET /v1/history answers.
type History struct {
	Host          string                `json:"host"`
	Since         time.Time             `json:"since"`
	Until         time.Time             `json:"until"`             // where the window ends: the next digest starts this host here
	Clipped       bool                  `json:"clipped,omitempty"` // since was further back than the host keeps: the window starts at MaxWindow
	Runs          []state.Run           `json:"runs"`
	Notifications []Note                `json:"notifications"`
	Failover      []state.FailoverEvent `json:"failover"`
	Problems      []string              `json:"problems"`
	Healthy       []string              `json:"healthy,omitempty"` // tasks with a failed run in Runs whose last run ended well
	Held          []string              `json:"held,omitempty"`    // updates a check holds and newer versions outside the range, as the last update run saw them
}

// HeldKey is the state database key (the policy-state table) under which the update task keeps Held.
const HeldKey = "task:update:held"

// AdvisoriesKey is the state database key (the policy-state table) under which the update task keeps the SecurityNotices it sent.
const AdvisoriesKey = "task:update:advisories"

// SecurityNotice is a warning of the update task that told only of security advisories, and which of those still cover a version that runs. The
// task brings it up to date after each run, and the warning is fixed once Open is empty.
type SecurityNotice struct {
	Title string            `json:"title"`
	From  time.Time         `json:"from"` // it was sent between From and To
	To    time.Time         `json:"to"`
	Open  map[string]string `json:"open"` // the image each advisory was told of, by the advisory's key
}

// markSecurity marks the messages whose security advisories are all gone as fixed.
func (h *History) markSecurity(notices []SecurityNotice) {
	for i, n := range h.Notifications {
		for _, s := range notices {
			if n.Source == h.Host+"/update" && n.Title == s.Title && !n.Created.Before(s.From) && !n.Created.After(s.To) {
				h.Notifications[i].Fixed = len(s.Open) == 0
			}
		}
	}
}

// Note is one notification as a history carries it.
type Note struct {
	Created         time.Time `json:"created"`
	Source          string    `json:"source"`
	Severity        string    `json:"severity"`
	Key             string    `json:"key,omitempty"`
	Title           string    `json:"title,omitempty"`
	Body            string    `json:"body,omitempty"`
	Status          string    `json:"status"`
	SuppressedCount int       `json:"suppressed_count,omitempty"`
	Fixed           bool      `json:"fixed,omitempty"` // what it told of is known not to hold any more
}

// Collect builds this host's history from since to now from its state database; problems, when given, is what /problems says now.
func Collect(ctx context.Context, db *state.DB, self string, since, now time.Time, problems func(context.Context) []string) (*History, error) {
	h := &History{Host: self, Since: since.UTC(), Until: now.UTC(), Runs: []state.Run{}, Notifications: []Note{}, Failover: []state.FailoverEvent{}, Problems: []string{}}
	if oldest := now.Add(-MaxWindow); h.Since.Before(oldest) {
		h.Since, h.Clipped = oldest.UTC(), true
	}
	runs, err := db.RunsBetween(ctx, h.Since, h.Until, ItemsTask, 0)
	if err != nil {
		return nil, err
	}
	h.Runs = append(h.Runs, runs...)
	asked := map[string]bool{}
	for _, r := range runs {
		if r.Status == state.StatusOK || asked[r.Task] {
			continue
		}
		asked[r.Task] = true
		last, err := db.Last(ctx, r.Task)
		if err != nil {
			return nil, err
		}
		if last != nil && last.Status == state.StatusOK {
			h.Healthy = append(h.Healthy, r.Task)
		}
	}
	msgs, err := db.NotificationsBetween(ctx, h.Since, h.Until, []string{manifest.SeverityWarn, manifest.SeverityCritical}, 0)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		body := m.Body
		if r := []rune(body); len(r) > maxNoteBody {
			body = string(r[:maxNoteBody]) + "…"
		}
		h.Notifications = append(h.Notifications, Note{Created: m.Created, Source: m.Source, Severity: m.Severity, Key: m.Key, Title: m.Title, Body: body,
			Status: m.Status, SuppressedCount: m.SuppressedCount})
	}
	sb, _, err := db.LoadShadow(ctx, AdvisoriesKey)
	if err != nil {
		return nil, err
	}
	var notices []SecurityNotice
	if sb != nil && json.Unmarshal(sb, &notices) == nil {
		h.markSecurity(notices)
	}
	events, err := db.FailoverEvents(ctx, "", h.Since, 0)
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		if FailoverKinds[e.Kind] && e.At.Before(h.Until) {
			h.Failover = append(h.Failover, e)
		}
	}
	b, at, err := db.LoadShadow(ctx, HeldKey)
	if err != nil {
		return nil, err
	}
	if b != nil && at.After(now.Add(-MaxWindow)) { // older: the update task no longer runs here
		_ = json.Unmarshal(b, &h.Held)
	}
	if problems != nil {
		h.Problems = append(h.Problems, problems(ctx)...)
	}
	return h, nil
}
