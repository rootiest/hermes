// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notices"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const (
	noticesKey = "task:provider-notices"
	// noticesFresh is how old another watcher's last good read may be before this one stands in for it: a few runs of the usual schedule.
	noticesFresh = time.Hour
	// noticesUnreadable is how long a feed may be unreadable before /problems says so.
	noticesUnreadable = 24 * time.Hour
	// noticesKept is how long a notice that is over is remembered.
	noticesKept = 60 * 24 * time.Hour
	// noticesText is how much of a notice's own words a message carries.
	noticesText = 900
	// noticesPage is how much the status page is given before the link: its messages end at 500 characters.
	noticesPage = 380
)

// NoticesState is what a watcher knows, kept in the state database and answered at GET /v1/provider-notices.
type NoticesState struct {
	Sending bool                  `json:"sending"` // the task is on: this watcher tells the owner
	Feeds   map[string]FeedHealth `json:"feeds"`
	Told    []ToldNotice          `json:"told"`
}

// FeedHealth is how reading a provider's feed goes.
type FeedHealth struct {
	LastOK       time.Time `json:"last_ok,omitzero"`
	FailingSince time.Time `json:"failing_since,omitzero"`
	Error        string    `json:"error,omitempty"`
}

// ToldNotice is a notice the owner was told of.
type ToldNotice struct {
	Provider string    `json:"provider"`
	IDs      []string  `json:"ids"`
	Title    string    `json:"title"`
	Link     string    `json:"link,omitempty"`
	Hosts    []string  `json:"hosts"`
	Marks    []string  `json:"marks"`
	Finished bool      `json:"finished,omitempty"`
	Until    time.Time `json:"until"` // when it stops counting as current if nobody closes it
	At       time.Time `json:"at"`    // when the owner was last told
	PageID   string    `json:"page_id,omitempty"`
}

// Current says whether the work is still ahead or going on.
func (t ToldNotice) Current(now time.Time) bool { return !t.Finished && now.Before(t.Until) }

func (t ToldNotice) same(o ToldNotice) bool { return t.Provider == o.Provider && shares(t.IDs, o.IDs) }

func shares(a, b []string) bool {
	return slices.ContainsFunc(a, func(s string) bool { return slices.Contains(b, s) })
}

// LoadNotices reads what this host's watcher knows; nil when it never ran.
func LoadNotices(ctx context.Context, db *state.DB) (*NoticesState, error) {
	b, _, err := db.LoadShadow(ctx, noticesKey)
	if err != nil || b == nil {
		return nil, err
	}
	var st NoticesState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("what was told of provider notices cannot be read: %w", err)
	}
	return &st, nil
}

// ProviderNotices reads the hosting providers' maintenance feeds and tells the owner once of each notice that can touch a server, and again when it changes or
// ends (docs/provider-notices.md). It acts on nothing a notice says. Every watcher reads the feeds; the first of the manifest's list whose own reading works
// tells, and what it told the others take over, so nothing is told twice when one stands in.
type ProviderNotices struct {
	Providers []notices.Provider
	Hosts     map[string][]notices.Host // by provider
	Nickname  func(host string) string
	Zone      *time.Location
	On        func() bool // whether this watcher tells the owner now: the manifest's mode, and no kill switch
	ReadOnly  bool        // a plan notes nothing in the state (the command line, beside a daemon that may be sending)
	Before    []string    // the watchers ahead of this one
	Others    []string    // every other watcher
	State     *state.DB
	Now       func() time.Time
	Fetch     func(ctx context.Context, provider string) ([]byte, error)
	Ask       func(ctx context.Context, host string) (*NoticesState, error)
	Send      func(ctx context.Context, severity, title, body, link string) error
	// Post puts a notice on the status page until it ends and gives its id; Withdraw takes one off. The message has gone out by then, so a page that cannot be
	// reached is logged and no more.
	Post     func(ctx context.Context, text string, until time.Time) (id string, err error)
	Withdraw func(ctx context.Context, id string) error
	Logf     func(string, ...any)

	pending []pendingNotice // of the plan being applied
}

type pendingNotice struct {
	notice   notices.Notice
	severity string
	title    string
	body     string
	pageID   string // the one on the status page now
}

func (*ProviderNotices) Name() string { return "provider-notices" }

func (t *ProviderNotices) now() time.Time {
	if t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

func (t *ProviderNotices) load(ctx context.Context) (*NoticesState, error) {
	st, err := LoadNotices(ctx, t.State)
	if err != nil {
		return nil, err // not an empty one: everything current would be told again
	}
	if st == nil {
		st = &NoticesState{}
	}
	if st.Feeds == nil {
		st.Feeds = map[string]FeedHealth{}
	}
	return st, nil
}

func (t *ProviderNotices) save(ctx context.Context, st *NoticesState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return t.State.SaveShadow(ctx, noticesKey, b, t.now())
}

// Plan reads the feeds and works out what to tell. How the reading went, and what the other watchers told, is saved by a dry run too.
func (t *ProviderNotices) Plan(ctx context.Context) (Plan, error) {
	now := t.now()
	st, err := t.load(ctx)
	if err != nil {
		return Plan{}, err
	}
	st.Sending = t.On()
	peers := map[string]*NoticesState{}
	for _, h := range t.Others {
		p, err := t.Ask(ctx, h)
		if err != nil {
			t.Logf("provider-notices: asking %s: %v", h, err)
			continue
		}
		peers[h] = p
		for _, o := range p.Told {
			st.adopt(o)
		}
	}
	st.Told = slices.DeleteFunc(st.Told, func(o ToldNotice) bool { return !o.Current(now) && now.Sub(o.At) > noticesKept })

	t.pending = nil
	var items []Item
	var note []string
	for _, p := range t.Providers {
		entries, err := t.read(ctx, p.ID)
		if ctx.Err() != nil {
			return Plan{}, ctx.Err()
		}
		fh := st.Feeds[p.ID]
		if err != nil {
			if fh.FailingSince.IsZero() {
				fh.FailingSince = now
			}
			fh.Error = cut(err.Error(), 200)
			st.Feeds[p.ID] = fh
			note = append(note, fmt.Sprintf("%s's feed could not be read: %s", p.Name, fh.Error))
			continue
		}
		st.Feeds[p.ID] = FeedHealth{LastOK: now}
		var tells string
		for _, h := range t.Before {
			if o := peers[h]; o != nil && o.Sending && now.Sub(o.Feeds[p.ID].LastOK) < noticesFresh {
				tells = h
				break
			}
		}
		found := notices.Judge(p, t.Hosts[p.ID], entries)
		current := 0
		for _, n := range found {
			if n.Current(now) {
				current++
			}
			if i := st.index(n); i >= 0 && n.Until().After(st.Told[i].Until) {
				st.Told[i].Until = n.Until() // an update that changes nothing still says the work goes on
			}
			if tells != "" {
				continue
			}
			if w := t.weigh(p, n, st, now); w != nil {
				t.pending = append(t.pending, *w)
				items = append(items, Item{Kind: "provider-notice", ID: p.ID + "/" + n.IDs[0], Reason: w.severity + ": " + w.title})
			}
		}
		if tells != "" {
			note = append(note, fmt.Sprintf("%s: %d current, told by %s", p.Name, current, tells))
		} else {
			note = append(note, fmt.Sprintf("%s: %d current", p.Name, current))
		}
	}
	if !t.ReadOnly {
		if err := t.save(ctx, st); err != nil {
			return Plan{}, err
		}
	}
	return Plan{Items: items, Note: strings.Join(note, "; ")}, nil
}

func (t *ProviderNotices) read(ctx context.Context, provider string) ([]notices.Entry, error) {
	b, err := t.Fetch(ctx, provider)
	if err != nil {
		return nil, err
	}
	return notices.Parse(b)
}

// index finds what was told of a notice; -1: nothing.
func (st *NoticesState) index(n notices.Notice) int {
	return slices.IndexFunc(st.Told, func(o ToldNotice) bool { return o.Provider == n.Provider && shares(o.IDs, n.IDs) })
}

// adopt takes over what another watcher told, so that it is not told again from here.
func (st *NoticesState) adopt(o ToldNotice) {
	i := slices.IndexFunc(st.Told, o.same)
	if i < 0 {
		st.Told = append(st.Told, o)
		return
	}
	mine := st.Told[i]
	if !o.At.Before(mine.At) {
		mine, o = o, mine
	}
	mine.IDs, mine.Marks = union(mine.IDs, o.IDs), union(mine.Marks, o.Marks)
	st.Told[i] = mine
}

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// weigh decides whether a notice is told now, and how; nil: it is not.
func (t *ProviderNotices) weigh(p notices.Provider, n notices.Notice, st *NoticesState, now time.Time) *pendingNotice {
	i := st.index(n)
	var names []string
	for _, h := range n.Hosts {
		names = append(names, t.Nickname(h))
	}
	who := strings.Join(names, ", ")
	w := &pendingNotice{notice: n, severity: manifest.SeverityNotice}
	switch {
	case i < 0:
		if !n.Current(now) {
			return nil // over before anyone could be told, or history
		}
		w.title = fmt.Sprintf("%s maintenance: %s", p.Name, who)
	case n.Finished:
		if st.Told[i].Finished {
			return nil
		}
		w.title, w.pageID = fmt.Sprintf("%s maintenance finished: %s", p.Name, who), st.Told[i].PageID
	default:
		fresh := slices.ContainsFunc(n.Marks, func(m string) bool { return !slices.Contains(st.Told[i].Marks, m) })
		if !fresh || !n.Current(now) {
			return nil
		}
		w.title, w.pageID = fmt.Sprintf("%s maintenance changed: %s", p.Name, who), st.Told[i].PageID
	}
	if n.Urgent(now) {
		w.severity = manifest.SeverityWarn
	}
	w.title = cut(w.title, 200)
	w.body = t.body(n, i >= 0)
	return w
}

func (t *ProviderNotices) body(n notices.Notice, again bool) string {
	parts := []string{n.Title}
	if when := t.when(n); when != "" && !n.Finished {
		parts = append(parts, when)
	}
	text := n.Text
	if again && len(n.Updates) > 0 {
		text = n.Updates[len(n.Updates)-1]
	} else if len(n.Updates) > 0 {
		text = cut(text, noticesText/2) + "\nLatest update: " + n.Updates[len(n.Updates)-1]
	}
	parts = append(parts, cut(text, noticesText))
	if !n.Finished {
		if n.Unsure != "" {
			parts = append(parts, n.Unsure)
		}
		parts = append(parts, "To hold this server's alerts meanwhile: hermes maintenance on")
	}
	if n.Link != "" {
		parts = append(parts, n.Link)
	}
	return strings.Join(parts, "\n\n")
}

// when says the time of the work in the owner's zone; empty when the text gives none that can be read.
func (t *ProviderNotices) when(n notices.Notice) string {
	if n.Start.IsZero() {
		return ""
	}
	const long = "Mon 2 Jan 15:04 MST"
	s := "Starts " + n.Start.In(t.Zone).Format(long)
	if !n.End.IsZero() {
		s = n.Start.In(t.Zone).Format("Mon 2 Jan 15:04") + " to " + n.End.In(t.Zone).Format(long)
	}
	return s
}

// Apply sends what the plan found. A notice counts as told only once its message is out, so one that fails is tried again at the next run.
func (t *ProviderNotices) Apply(ctx context.Context, p Plan) ([]Outcome, error) {
	if len(t.pending) != len(p.Items) {
		return nil, errors.New("the plan is not the one just made")
	}
	st, err := t.load(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Outcome, len(p.Items))
	for i, w := range t.pending {
		n := w.notice
		if err := t.Send(ctx, w.severity, w.title, w.body, n.Link); err != nil {
			out[i] = Outcome{State: state.ItemFailed, Err: err.Error()}
			continue
		}
		told := ToldNotice{Provider: n.Provider, IDs: n.IDs, Title: n.Title, Link: n.Link, Hosts: n.Hosts, Marks: n.Marks, Finished: n.Finished,
			Until: n.Until(), At: t.now(), PageID: w.pageID}
		st.adopt(told)
		if err := t.save(ctx, st); err != nil { // before the page: a message must not go out twice because a page was slow
			return nil, fmt.Errorf("the message went out, but that could not be noted: %w", err)
		}
		if id := t.page(ctx, w); id != told.PageID {
			st.Told[slices.IndexFunc(st.Told, told.same)].PageID = id
			if err := t.save(ctx, st); err != nil {
				return nil, err
			}
		}
		out[i] = Outcome{State: state.ItemDone}
	}
	return out, nil
}

// page brings the status page in line with a notice just told, and gives the id of what is on it now.
func (t *ProviderNotices) page(ctx context.Context, w pendingNotice) string {
	if w.pageID != "" {
		if err := t.Withdraw(ctx, w.pageID); err != nil {
			t.Logf("provider-notices: withdrawing the old notice from the status page: %v", err)
		}
	}
	if w.notice.Finished {
		return ""
	}
	text := w.title + ". " + w.notice.Title + "."
	if when := t.when(w.notice); when != "" {
		text += " " + when + "."
	}
	text = cut(text, noticesPage)
	if w.notice.Link != "" {
		text += " " + w.notice.Link
	}
	id, err := t.Post(ctx, text, w.notice.Until())
	if err != nil {
		t.Logf("provider-notices: posting on the status page: %v", err)
		return ""
	}
	return id
}

// Problems says which feed has been unreadable for a day: until it is read again, no news from it does not mean no maintenance.
func (t *ProviderNotices) Problems(ctx context.Context) []string {
	st, err := t.load(ctx)
	if err != nil {
		return []string{"provider-notices: " + err.Error()}
	}
	var out []string
	for _, p := range t.Providers {
		if f := st.Feeds[p.ID]; !f.FailingSince.IsZero() && t.now().Sub(f.FailingSince) > noticesUnreadable {
			out = append(out, fmt.Sprintf("provider-notices: %s's maintenance feed has been unreadable since %s UTC, so its maintenance is not announced: %s",
				p.Name, f.FailingSince.UTC().Format("2006-01-02 15:04"), f.Error))
		}
	}
	return out
}

// CurrentNotice is the notice to name when a host stopped unexpectedly: one told for it whose work is not over, or ended in the last hours.
func (st *NoticesState) CurrentNotice(host string, now time.Time) *ToldNotice {
	for _, n := range slices.Backward(slices.SortedFunc(slices.Values(st.Told), func(a, b ToldNotice) int { return a.At.Compare(b.At) })) {
		if slices.Contains(n.Hosts, host) && (n.Current(now) || n.Finished && now.Sub(n.At) < 6*time.Hour) {
			return &n
		}
	}
	return nil
}

// cut shortens a text to about n bytes, at a word, on a character's edge.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = strings.ToValidUTF8(s[:n], "")
	if i := strings.LastIndexAny(s, " \n"); i > n/2 {
		s = s[:i]
	}
	return s + " ..."
}

// SortedProviders is the manifest's providers by name, so that every run takes them in the same order.
func SortedProviders(m map[string]manifest.NoticeProvider) []string {
	return slices.Sorted(maps.Keys(m))
}
