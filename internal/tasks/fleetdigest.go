// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Routes the fleet digest is sent on (docs/digest.md, "Routes").
const (
	DigestRoute     = "digest"
	DigestPushRoute = "digest-push"
	digestKey       = "fleet-digest"
	digestMarksKey  = "task:digest:marks" // the state database key (the policy-state table) of where the last delivered digest left each host
	digestTagsKey   = "task:digest:tags"  // what the owner said of issues (digest.Tag by issue ID)
	digestFirst     = 7 * 24 * time.Hour  // the first digest's window, and a host never covered before
	digestItems     = 100                 // most lines kept as items of the run: under the default max_objects (200), so a bad week is never refused
)

// FleetDigest is the weekly fleet digest (docs/digest.md). It runs on the witness: its plan asks every host for its history since the last digest
// that covered it and renders the message (one item per line, so `hermes tasks plan digest` shows it); applying it sends the message and, for a week
// that was not clean, a short push, then moves each host's mark to where its history ended. A dry-run sends nothing and moves nothing.
type FleetDigest struct {
	Hosts []string
	// Fetch asks one host for its history since a time (GET /v1/history).
	Fetch func(ctx context.Context, host string, since time.Time) (*digest.History, error)
	// Findings are the current held and newer updates (update-available) and icon findings of the fleet.
	Findings func(ctx context.Context) (updates, icons []digest.Finding)
	// Send sends a message on a route; data, when given, is what an email lays out as its header.
	Send  func(ctx context.Context, route, severity, title, body, key string, data map[string]string) error
	State *state.DB
	// OnDemand is a digest asked for by hand: the last 7 days, sent without the push, and the weekly digest's marks stay as they are, so the next
	// one covers its whole week.
	OnDemand bool
	Now      func() time.Time
	Logf     func(string, ...any)

	mu      sync.Mutex
	pending *digestPlan
}

type digestPlan struct {
	report digest.Report
	until  map[string]time.Time
}

// digestMarks is what the witness keeps between digests.
type digestMarks struct {
	Hosts     map[string]time.Time `json:"hosts"`               // where the last delivered digest left each host
	Delivered time.Time            `json:"delivered,omitempty"` // when the last digest was delivered
}

func (*FleetDigest) Name() string { return "digest" }

func (d *FleetDigest) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *FleetDigest) marks(ctx context.Context) digestMarks {
	m := digestMarks{Hosts: map[string]time.Time{}}
	if d.State == nil {
		return m
	}
	if b, _, err := d.State.LoadShadow(ctx, digestMarksKey); err == nil && b != nil {
		_ = json.Unmarshal(b, &m)
		if m.Hosts == nil {
			m.Hosts = map[string]time.Time{}
		}
	}
	return m
}

// LastDone is when the last digest was delivered (zero: never), so a Monday the witness missed is sent when it is back instead of a week late
// (docs/digest.md, decision 1). A witness that never delivered one waits for its first slot.
func (d *FleetDigest) LastDone(ctx context.Context) time.Time { return d.marks(ctx).Delivered }

func (d *FleetDigest) Plan(ctx context.Context) (Plan, error) {
	now := d.now()
	marks := d.marks(ctx)
	in := digest.Input{Now: now, Hosts: d.Hosts, Tags: d.tags(ctx)}
	until := map[string]time.Time{}
	for _, h := range d.Hosts {
		since, ok := marks.Hosts[h]
		if !ok || since.After(now) || d.OnDemand {
			since = now.Add(-digestFirst)
		}
		hist, err := d.Fetch(ctx, h, since)
		if err != nil || hist == nil {
			in.Unreachable = append(in.Unreachable, h)
			until[h] = since // still uncovered from here, also when it has no mark yet (the first digest)
			continue
		}
		in.Histories = append(in.Histories, hist)
		until[h] = hist.Until
	}
	if len(in.Histories) == 0 {
		return Plan{}, errors.New("no host answered: nothing to make a digest of")
	}
	if d.Findings != nil {
		in.Updates, in.Icons = d.Findings(ctx)
	}
	rep := digest.Render(in)
	// the first item is the digest itself: a clean week has no lines, and a plan without items is never applied
	items := []Item{{Kind: "digest", ID: now.Format("2006-01-02"), Reason: rep.Title}}
	for i, l := range rep.Lines {
		if i == digestItems {
			items = append(items, Item{Kind: "digest", ID: "more", Reason: fmt.Sprintf("%d more lines", len(rep.Lines)-i)})
			break
		}
		items = append(items, Item{Kind: "digest-line", ID: fmt.Sprintf("%s/%s/%d", l.Section, l.Host, i+1), Reason: l.Text})
	}
	d.mu.Lock()
	d.pending = &digestPlan{report: rep, until: until}
	d.mu.Unlock()
	return Plan{Items: items, Note: rep.Title}, nil
}

// Apply sends the digest planned last, and the push when the week was not clean. The marks move only once the digest was delivered, so one that
// could not be sent is said again in full next time.
func (d *FleetDigest) Apply(ctx context.Context, p Plan) ([]Outcome, error) {
	d.mu.Lock()
	pl := d.pending
	d.mu.Unlock()
	if pl == nil {
		return nil, errors.New("no digest was planned")
	}
	rep := pl.report
	if err := d.Send(ctx, DigestRoute, manifest.SeverityNotice, rep.Title, rep.Body, digestKey,
		map[string]string{"heading": digest.Heading, "summary": rep.Summary, "date": rep.Date}); err != nil {
		return nil, fmt.Errorf("sending the digest: %w", err)
	}
	out := make([]Outcome, len(p.Items))
	for i := range out {
		out[i] = Outcome{State: state.ItemDone}
	}
	if d.OnDemand {
		return out, nil
	}
	if !rep.Clean {
		if err := d.Send(ctx, DigestPushRoute, manifest.SeverityWarn, rep.PushTitle, rep.PushBody, digestKey+"-push", nil); err != nil {
			// the digest itself went out: the push is a convenience, so its failure is logged, not a reason to send the digest again
			if d.Logf != nil {
				d.Logf("task digest: the digest was sent, the push was not: %v", err)
			}
		}
	}
	marks := d.marks(ctx)
	for h, t := range pl.until {
		marks.Hosts[h] = t
	}
	marks.Delivered = d.now()
	if d.State != nil {
		b, _ := json.Marshal(marks)
		if err := d.State.SaveShadow(ctx, digestMarksKey, b, d.now()); err != nil {
			return nil, fmt.Errorf("the digest was sent, but remembering where it left each host failed (the next one repeats this week): %w", err)
		}
	}
	return out, nil
}

func (d *FleetDigest) tags(ctx context.Context) map[string]digest.Tag {
	tags := map[string]digest.Tag{}
	if d.State == nil {
		return tags
	}
	if b, _, err := d.State.LoadShadow(ctx, digestTagsKey); err == nil && b != nil {
		_ = json.Unmarshal(b, &tags)
	}
	if tags == nil {
		tags = map[string]digest.Tag{}
	}
	return tags
}

// Issues are the issues the digest would show now, with their tags.
func (d *FleetDigest) Issues(ctx context.Context) ([]digest.Line, error) {
	if _, err := d.Plan(ctx); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []digest.Line
	for _, l := range d.pending.report.Lines {
		if l.ID != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

// Tag keeps what the owner says of an issue: digest.Fixed, digest.Ignored until a time, or digest.Broken, which takes back what was said.
func (d *FleetDigest) Tag(ctx context.Context, l digest.Line, st string, until time.Time) error {
	switch {
	case st == digest.Ignored && l.Severity == "critical":
		return errors.New("it is critical: it can be fixed, not ignored")
	case st == digest.Fixed && l.Section == digest.SecNow:
		return errors.New("its host still reports it now: it is shown as fixed once that ends")
	case st == digest.Broken && l.State == digest.Fixed && d.tags(ctx)[l.ID].State != digest.Fixed:
		return errors.New("Hermes sees that it no longer holds")
	}
	now := d.now()
	tags := d.tags(ctx)
	for id, t := range tags { // a tag outlives the longest window a digest can cover
		if now.Sub(t.At) > 2*digest.MaxWindow && now.After(t.Until) {
			delete(tags, id)
		}
	}
	if st == digest.Broken {
		delete(tags, l.ID)
	} else {
		tags[l.ID] = digest.Tag{State: st, At: now, Until: until}
	}
	b, _ := json.Marshal(tags)
	return d.State.SaveShadow(ctx, digestTagsKey, b, now)
}
