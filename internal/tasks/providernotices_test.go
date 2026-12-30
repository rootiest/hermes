// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notices"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// noticesNet is two watchers, first and second, reading the same feed.
type noticesNet struct {
	now     time.Time
	feed    string
	broken  map[string]bool // whose reading of the feed fails
	down    map[string]bool // who does not answer the other
	refuse  bool            // the notifier takes nothing
	w       map[string]*noticesWatcher
	page    map[string]string
	pageErr error
}

type noticesWatcher struct {
	t    *ProviderNotices
	g    *rig
	sent []string // severity | title
	body string
}

func entry(id, title, text, at string) string {
	return fmt.Sprintf(`<entry><id>%s</id><title>%s</title><link href="https://status.example/%s"/><updated>%s</updated><summary type="html">%s</summary></entry>`, id, title, id, at, text)
}

func (n *noticesNet) say(entries ...string) {
	n.feed = `<feed xmlns="http://www.w3.org/2005/Atom">` + strings.Join(entries, "") + `</feed>`
}

func newNoticesNet(t *testing.T) *noticesNet {
	t.Helper()
	n := &noticesNet{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC), broken: map[string]bool{}, down: map[string]bool{}, w: map[string]*noticesWatcher{}, page: map[string]string{}}
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"first", "second"} {
		w := &noticesWatcher{}
		other := []string{"second", "first"}[i]
		w.t = &ProviderNotices{
			Providers: []notices.Provider{{ID: "acme", Name: "Acme", Match: regexp.MustCompile("(?i)maintenance"),
				Locations: map[string]*regexp.Regexp{"here": regexp.MustCompile("Here"), "there": regexp.MustCompile("There")}}},
			Hosts: map[string][]notices.Host{"acme": {{Name: "atlas", Location: "here"}}}, Nickname: strings.ToTitle, Zone: zone,
			On: func() bool { return true }, Others: []string{other}, Now: func() time.Time { return n.now }, Logf: t.Logf,
			Fetch: func(context.Context, string) ([]byte, error) {
				if n.broken[name] {
					return nil, errors.New("it answered 503")
				}
				return []byte(n.feed), nil
			},
			Ask: func(ctx context.Context, h string) (*NoticesState, error) {
				if n.down[h] {
					return nil, errors.New("timeout")
				}
				st, err := LoadNotices(ctx, n.w[h].g.db)
				if st == nil {
					st = &NoticesState{}
				}
				b, _ := json.Marshal(st) // as over the API
				var out NoticesState
				_ = json.Unmarshal(b, &out)
				return &out, err
			},
			Send: func(_ context.Context, sev, title, body, _ string) error {
				if n.refuse {
					return errors.New("no notifier took it")
				}
				w.sent, w.body = append(w.sent, sev+" | "+title), body
				return nil
			},
			Post: func(_ context.Context, text string, _ time.Time) (string, error) {
				if n.pageErr != nil {
					return "", n.pageErr
				}
				id := fmt.Sprintf("%s-%d", name, len(n.page)+1)
				n.page[id] = text
				return id, nil
			},
			Withdraw: func(_ context.Context, id string) error { delete(n.page, id); return n.pageErr },
		}
		if i == 1 {
			w.t.Before = []string{"first"}
		}
		cfg := sched(t, "every 15m")
		cfg.Mode, cfg.MaxObjects = manifest.ModeOn, 200
		w.g = newRig(t, Entry{w.t, cfg})
		w.t.State = w.g.db
		n.w[name] = w
	}
	return n
}

// run has both watchers take a turn, and gives what each sent in it.
func (n *noticesNet) run(t *testing.T) (first, second []string) {
	t.Helper()
	for _, name := range []string{"first", "second"} {
		w := n.w[name]
		w.sent = nil
		if n.down[name] {
			continue
		}
		r, err := w.g.r.Run(bg, "provider-notices", RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if (r.Status != state.StatusOK) != (n.refuse && len(r.Items) > 0) {
			t.Fatalf("%s: %s %s", name, r.Status, r.Error)
		}
	}
	n.now = n.now.Add(15 * time.Minute)
	return n.w["first"].sent, n.w["second"].sent
}

func want(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: sent %q, want %q", what, got, want)
	}
}

const at = "2026-12-30T11:00:00Z"

func TestProviderNoticesLife(t *testing.T) {
	n := newNoticesNet(t)
	old := entry("0", "Maintenance Here", "Long ago.", "2026-11-01T00:00:00Z")
	elsewhere := entry("9", "Maintenance There", "Shortly.", at)
	n.say(old, elsewhere)
	a, b := n.run(t)
	want(t, "history and another location", append(a, b...))

	n.say(entry("1", "Maintenance Here", "January 4 from 18:00 to 20:00 UTC.", at), old)
	a, b = n.run(t)
	want(t, "a new notice", a, "notice | Acme maintenance: ATLAS")
	want(t, "the second watcher", b)
	if body := n.w["first"].body; !strings.Contains(body, "Mon 4 Jan 13:00 to Mon 4 Jan 15:00 EST") || !strings.Contains(body, "https://status.example/1") {
		t.Errorf("the message has not the owner's time or the link:\n%s", body)
	}
	if len(n.page) != 1 {
		t.Errorf("on the status page: %v", n.page)
	}
	a, b = n.run(t)
	want(t, "the same again", append(a, b...))

	n.say(entry("1", "Maintenance Here", "January 4 from 19:00 to 21:00 UTC.", at))
	a, b = n.run(t)
	want(t, "a new time", a, "notice | Acme maintenance changed: ATLAS")
	want(t, "the second watcher", b)
	if len(n.page) != 1 {
		t.Errorf("a changed notice left %d on the status page", len(n.page))
	}

	n.say(entry("1", "Maintenance Here", "January 4 from 19:00 to 21:00 UTC. UPDATE: This is now complete.", at))
	a, b = n.run(t)
	want(t, "the end", a, "notice | Acme maintenance finished: ATLAS")
	want(t, "the second watcher", b)
	if len(n.page) != 0 {
		t.Errorf("a finished notice is still on the status page: %v", n.page)
	}
	a, b = n.run(t)
	want(t, "after the end", append(a, b...))
}

func TestProviderNoticesUrgent(t *testing.T) {
	n := newNoticesNet(t)
	n.say(entry("1", "Maintenance Here", "Work starts shortly.", at), entry("2", "Emergency Maintenance", "January 4, 18:00 UTC.", at))
	a, _ := n.run(t)
	want(t, "urgent", a, "warn | Acme maintenance: ATLAS", "warn | Acme maintenance: ATLAS")
	if !strings.Contains(n.w["first"].body, "names no location") {
		t.Errorf("the message does not say why it is for this server:\n%s", n.w["first"].body)
	}
}

// The second watcher tells when the first is down, or up and blind; the first does not repeat it when it is back.
func TestProviderNoticesStandIn(t *testing.T) {
	for _, how := range []string{"down", "blind"} {
		t.Run(how, func(t *testing.T) {
			n := newNoticesNet(t)
			n.say(entry("9", "Maintenance There", "x", at))
			n.run(t)
			if how == "down" {
				n.down["first"] = true
			} else {
				n.broken["first"] = true
			}
			n.now = n.now.Add(2 * time.Hour)
			n.say(entry("1", "Maintenance Here", "January 4, 18:00 UTC.", at))
			a, b := n.run(t)
			want(t, "the first", a)
			want(t, "the stand-in", b, "notice | Acme maintenance: ATLAS")
			n.down["first"], n.broken["first"] = false, false
			a, b = n.run(t)
			want(t, "with the first back", append(a, b...))
			n.say(entry("1", "Maintenance Here", "January 4, 18:00 UTC. UPDATE: This is now complete.", at))
			a, b = n.run(t)
			want(t, "the end, from the first", a, "notice | Acme maintenance finished: ATLAS")
			want(t, "the second", b)
		})
	}
	t.Run("dry-run", func(t *testing.T) {
		n := newNoticesNet(t)
		n.w["first"].t.On = func() bool { return false }
		n.w["first"].g.r.Entries[0].Cfg.Mode = manifest.ModeDryRun
		n.say(entry("1", "Maintenance Here", "January 4, 18:00 UTC.", at))
		a, b := n.run(t)
		want(t, "a watcher that only plans", a)
		want(t, "the second", b, "notice | Acme maintenance: ATLAS")
	})
}

func TestProviderNoticesNotSent(t *testing.T) {
	n := newNoticesNet(t)
	n.say(entry("1", "Maintenance Here", "January 4, 18:00 UTC.", at))
	n.refuse = true
	n.run(t)
	n.refuse, n.pageErr = false, errors.New("no page answered")
	a, _ := n.run(t)
	want(t, "the next run, with the status page down", a, "notice | Acme maintenance: ATLAS")
	a, _ = n.run(t)
	want(t, "after that", a)
}

func TestProviderNoticesUnreadable(t *testing.T) {
	n := newNoticesNet(t)
	n.say(entry("1", "Maintenance Here", "January 4, 18:00 UTC.", at))
	n.run(t)
	w := n.w["first"].t
	n.feed = "<html>Just a moment...</html>"
	n.run(t)
	if p := w.Problems(bg); len(p) != 0 {
		t.Errorf("at once: %q", p)
	}
	n.now = n.now.Add(25 * time.Hour)
	n.run(t)
	if p := w.Problems(bg); len(p) != 1 || !strings.Contains(p[0], "Acme's maintenance feed has been unreadable since 2026-12-30 12:15 UTC") {
		t.Errorf("after a day: %q", p)
	}
	n.say(entry("1", "Maintenance Here", "January 4, 18:00 UTC.", at))
	n.run(t)
	if p := w.Problems(bg); len(p) != 0 {
		t.Errorf("read again: %q", p)
	}
}

func TestCurrentNotice(t *testing.T) {
	now := time.Now()
	st := &NoticesState{Told: []ToldNotice{
		{Title: "over", Hosts: []string{"a"}, Finished: true, At: now.Add(-24 * time.Hour), Until: now.Add(time.Hour)},
		{Title: "lapsed", Hosts: []string{"a"}, At: now.Add(-90 * time.Hour), Until: now.Add(-time.Hour)},
		{Title: "just over", Hosts: []string{"b"}, Finished: true, At: now.Add(-time.Hour), Until: now},
		{Title: "on", Hosts: []string{"c", "d"}, At: now.Add(-time.Hour), Until: now.Add(time.Hour)},
	}}
	for host, want := range map[string]string{"a": "", "b": "just over", "d": "on", "e": ""} {
		got := ""
		if n := st.CurrentNotice(host, now); n != nil {
			got = n.Title
		}
		if got != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
}
