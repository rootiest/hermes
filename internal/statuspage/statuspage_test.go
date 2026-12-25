// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package statuspage

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var t0 = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

// fakePage is the page's /messages: the same answers, with no audience check.
type fakePage struct {
	mu      sync.Mutex
	msgs    map[string]Message
	down    bool
	auth    string
	srv     *httptest.Server
	refused string
	woken   int
}

func newFake(t *testing.T) *fakePage {
	f := &fakePage{msgs: map[string]Message{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePage) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = r.Header.Get("Authorization")
	if f.down {
		http.Error(w, "gone", http.StatusBadGateway)
		return
	}
	if f.refused != "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": f.refused})
		return
	}
	switch {
	case r.Method == http.MethodPost:
		var m Message
		json.NewDecoder(r.Body).Decode(&m)
		if _, ok := f.msgs[m.ID]; !ok {
			if m.Wake {
				f.woken++
			}
			m.Wake = false // as the page: never stored
			f.msgs[m.ID] = m
		}
	case r.Method == http.MethodGet:
		list := []Message{}
		for _, m := range f.msgs {
			list = append(list, m)
		}
		json.NewEncoder(w).Encode(map[string]any{"messages": list})
	case r.Method == http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/messages/")
		m, ok := f.msgs[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		m.Deleted, m.Text = true, ""
		f.msgs[id] = m
	}
}

func rig(t *testing.T) (*Client, *fakePage, *fakePage) {
	a, b := newFake(t), newFake(t)
	return &Client{Pages: []Page{{Host: "heracles", URL: a.srv.URL}, {Host: "atlas", URL: b.srv.URL}}, Token: "tok", Now: func() time.Time { return t0 }}, a, b
}

func message(id string) Message {
	return Message{ID: id, At: t0, To: []string{"public"}, Severity: "warn", Text: "hello " + id}
}

func TestPostReachesEveryPageAndSaysSo(t *testing.T) {
	c, a, b := rig(t)
	m := message("m1")
	text, ok := ReportPost(m, c.Post(context.Background(), m))
	if !ok || !strings.Contains(text, "heracles, atlas") || len(a.msgs) != 1 || len(b.msgs) != 1 {
		t.Fatalf("%v %q", ok, text)
	}
	if a.auth != "Bearer tok" {
		t.Errorf("the token was not sent: %q", a.auth)
	}
}

func TestPartialPostSaysWhoMissedItAndSyncCatchesUp(t *testing.T) {
	c, _, b := rig(t)
	b.down = true
	m := message("m1")
	text, ok := ReportPost(m, c.Post(context.Background(), m))
	if ok || !strings.Contains(text, "heracles only") || !strings.Contains(text, "atlas:") || !strings.Contains(text, "sync") {
		t.Fatalf("%v %q", ok, text)
	}
	if _, err := c.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "atlas") {
		t.Fatalf("a sync with a page down: %v", err)
	}
	b.down = false
	r, err := c.Sync(context.Background())
	if err != nil || r.Copied != 1 || b.msgs["m1"].Text != "hello m1" || !b.msgs["m1"].At.Equal(t0) {
		t.Fatalf("%+v %v %+v", r, err, b.msgs)
	}
	r, err = c.Sync(context.Background())
	if text, ok := ReportSync(r, err); !ok || !strings.Contains(text, "already agree") {
		t.Errorf("a second sync: %q", text)
	}
}

// Every failure the same on both pages reads as one, in the page's own words.
func TestPostRefusedByThePagesGivesTheirReason(t *testing.T) {
	c, a, b := rig(t)
	a.refused, b.refused = `"famly" is not an audience: public, signed-in, vip`, `"famly" is not an audience: public, signed-in, vip`
	m := message("m1")
	text, ok := ReportPost(m, c.Post(context.Background(), m))
	if ok || !strings.HasPrefix(text, "Not posted: ") || strings.Count(text, "not an audience") != 1 || strings.Contains(text, "heracles") {
		t.Fatalf("%v %q", ok, text)
	}
}

// A withdrawal a page missed is finished by sync, and a withdrawn message is not copied back.
func TestSyncFinishesAWithdrawal(t *testing.T) {
	c, a, b := rig(t)
	ctx := context.Background()
	m := message("m1")
	c.Post(ctx, m)
	b.down = true
	text, ok := ReportDelete("m1", c.Delete(ctx, "m1"))
	if ok || !strings.Contains(text, "heracles only") {
		t.Fatalf("%v %q", ok, text)
	}
	b.down = false
	r, err := c.Sync(ctx)
	if err != nil || r.Withdrawn != 1 || !b.msgs["m1"].Deleted || r.Copied != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if !a.msgs["m1"].Deleted {
		t.Error("the first page lost its withdrawal")
	}
}

func TestDeleteOfAnUnknownID(t *testing.T) {
	c, _, _ := rig(t)
	if text, ok := ReportDelete("nope", c.Delete(context.Background(), "nope")); ok || !strings.Contains(text, "No page") {
		t.Fatalf("%v %q", ok, text)
	}
}

func TestDeleteOnTheOnlyPageThatHasIt(t *testing.T) {
	c, a, _ := rig(t)
	a.msgs["m1"] = message("m1")
	if text, ok := ReportDelete("m1", c.Delete(context.Background(), "m1")); !ok || !strings.Contains(text, "heracles") {
		t.Fatalf("%v %q", ok, text)
	}
}

func TestListMergesAndSaysWhatDiffers(t *testing.T) {
	c, a, b := rig(t)
	newer := message("m2")
	newer.At = t0.Add(time.Minute)
	a.msgs["m1"], b.msgs["m1"] = message("m1"), message("m1")
	a.msgs["m2"] = newer
	entries, results := c.List(context.Background())
	if len(entries) != 2 || entries[0].ID != "m2" || len(entries[0].Missing) != 1 || entries[0].Missing[0] != "atlas" {
		t.Fatalf("%+v", entries)
	}
	text, ok := ReportList(entries, results, 0)
	if !ok || !strings.Contains(text, "[missing on atlas: run sync]") {
		t.Fatalf("%v %q", ok, text)
	}
	b.down = true
	entries, results = c.List(context.Background())
	text, ok = ReportList(entries, results, 0)
	if ok || !strings.Contains(text, "atlas could not be read") || strings.Contains(text, "missing on atlas") {
		t.Errorf("a page that cannot be read is not one that lacks the message: %v %q", ok, text)
	}
}

func parsePost(t *testing.T, args ...string) (Message, error) {
	t.Helper()
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := AddPostFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return f.Message(fs.Args(), "me", t0)
}

func TestPostFlags(t *testing.T) {
	m, err := parsePost(t, "--to", "vip, family", "--severity", "critical", "Photos", "is", "down")
	if err != nil || m.Text != "Photos is down" || m.Severity != "critical" || len(m.To) != 2 || m.To[1] != "family" || m.ID == "" || !m.At.Equal(t0) {
		t.Fatalf("%+v %v", m, err)
	}
	for name, args := range map[string][]string{
		"no audience":       {"hello"},
		"empty audience":    {"--to", " , ", "hello"},
		"no text":           {"--to", "public"},
		"bad severity":      {"--to", "public", "--severity", "urgent", "hello"},
		"flag after text":   {"--to", "public", "hello", "--severity", "warn"},
		"flag= after text":  {"hello", "--to=public"},
		"common after text": {"--to", "public", "hello", "--manifest", "m.yaml"},
	} {
		if m, err := parsePost(t, args...); err == nil {
			t.Errorf("%s: accepted %+v", name, m)
		}
	}
}

func TestIDsAreValidAndDiffer(t *testing.T) {
	a, b := NewID(), NewID()
	if a == b || len(a) < 8 {
		t.Errorf("%q %q", a, b)
	}
}

func TestCommand(t *testing.T) {
	c, a, b := rig(t)
	ctx := context.Background()
	out := c.Command(ctx, "post --to signed-in --severity notice Back   in an hour", "rootiest")
	if !strings.HasPrefix(out, "Posted ") || len(a.msgs) != 1 || len(b.msgs) != 1 {
		t.Fatalf("%q", out)
	}
	var id string
	for k, m := range a.msgs {
		id = k
		if m.Text != "Back in an hour" || m.By != "rootiest" || m.To[0] != "signed-in" || m.Severity != "notice" {
			t.Errorf("%+v", m)
		}
	}
	if out := c.Command(ctx, "list", "x"); !strings.Contains(out, id) || !strings.HasPrefix(out, "```\n") {
		t.Errorf("list: %q", out)
	}
	if out := c.Command(ctx, "delete "+id, "x"); !strings.HasPrefix(out, "Withdrew ") {
		t.Errorf("delete: %q", out)
	}
	if out := c.Command(ctx, "sync", "x"); !strings.Contains(out, "already agree") {
		t.Errorf("sync: %q", out)
	}
	for line, want := range map[string]string{
		"":                   "post --to",
		"help":               "post --to",
		"nonsense":           "Unknown",
		"post hello":         "--to is required",
		"post --bogus hello": "Not posted",
		"delete":             "Say which",
		"delete a b":         "Say which",
	} {
		if out := c.Command(ctx, line, "x"); !strings.Contains(out, want) {
			t.Errorf("%q: %q", line, out)
		}
	}
}

// sender remembers what it was asked to send and answers rc.
type sender struct {
	got []notify.Message
	rc  notify.Receipt
	err error
}

func (s *sender) send(_ context.Context, n notify.Message) (notify.Receipt, error) {
	s.got = append(s.got, n)
	return s.rc, s.err
}

func delivered() *sender {
	return &sender{rc: notify.Receipt{Status: state.NotifyDelivered, Route: "warn"}}
}

func parsed(t *testing.T, args ...string) (Message, bool, error) {
	t.Helper()
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := AddPostFlags(fs)
	if err := fs.Parse(args); err != nil {
		return Message{}, false, err
	}
	m, err := f.Message(fs.Args(), "me", t0)
	return m, f.Notify(), err
}

func TestNotifyFlagTakesAnyYesOrNo(t *testing.T) {
	for v, want := range map[string]bool{"yes": true, "Y": true, "true": true, "ON": true, "1": true, "no": false, "n": false, "False": false, "off": false, "0": false} {
		if _, got, err := parsed(t, "--to", "public", "--notify", v, "hello"); err != nil || got != want {
			t.Errorf("%s: %v %v", v, got, err)
		}
	}
	if _, got, err := parsed(t, "--to", "public", "hello"); err != nil || got {
		t.Errorf("the default: %v %v", got, err)
	}
	if m, got, err := parsed(t, "--to", "public", "--notify", "yes", "hello"); err != nil || !got || m.Text != "hello" {
		t.Errorf("the yes must not join the text: %+v %v %v", m, got, err)
	}
	if m, _, err := parsed(t, "--to", "public", "--notify", "Photos", "is", "down"); err == nil {
		t.Errorf("a word that is not yes or no was taken: %+v", m)
	}
}

func TestToNone(t *testing.T) {
	for _, none := range []string{"none", "nobody", "NONE"} {
		if m, on, err := parsed(t, "--to", none, "--notify", "yes", "hello"); err != nil || !on || len(m.To) != 0 {
			t.Errorf("%s: %+v %v %v", none, m, on, err)
		}
	}
	for name, args := range map[string][]string{
		"no notification":   {"--to", "none", "hello"},
		"notify no":         {"--to", "none", "--notify", "no", "hello"},
		"listed with a one": {"--to", "none,public", "--notify", "yes", "hello"},
		"notify after text": {"--to", "public", "hello", "--notify", "yes"},
		"still needs a to":  {"--notify", "yes", "hello"},
	} {
		if m, _, err := parsed(t, args...); err == nil {
			t.Errorf("%s: accepted %+v", name, m)
		}
	}
}

func TestPublish(t *testing.T) {
	ctx := context.Background()
	t.Run("page alone", func(t *testing.T) {
		c, a, _ := rig(t)
		s := delivered()
		c.Notify = s.send
		if text, ok := c.Publish(ctx, message("aaaaaaaa"), false); !ok || strings.Contains(text, "Notification") || len(a.msgs) != 1 || len(s.got) != 0 {
			t.Errorf("%q %v %d %d", text, ok, len(a.msgs), len(s.got))
		}
	})
	t.Run("page and notification", func(t *testing.T) {
		c, a, b := rig(t)
		s := delivered()
		c.Notify = s.send
		m := message("aaaaaaaa")
		m.By = "rootiest"
		text, ok := c.Publish(ctx, m, true)
		if !ok || !strings.HasPrefix(text, "Posted ") || !strings.Contains(text, "Notification sent") || len(a.msgs) != 1 || len(b.msgs) != 1 || len(s.got) != 1 {
			t.Fatalf("%q %v", text, ok)
		}
		if n := s.got[0]; n.Severity != "warn" || n.Body != m.Text || n.Title != "Status page, for public, from rootiest" || n.Source != "status" {
			t.Errorf("%+v", n)
		}
	})
	t.Run("notification alone reaches no page", func(t *testing.T) {
		c, a, b := rig(t)
		s := delivered()
		c.Notify = s.send
		m := message("aaaaaaaa")
		m.To = nil
		text, ok := c.Publish(ctx, m, true)
		if !ok || strings.Contains(text, "Posted") || len(a.msgs)+len(b.msgs) != 0 || len(s.got) != 1 || s.got[0].Title != "Status message" {
			t.Errorf("%q %v %+v", text, ok, s.got)
		}
	})
	t.Run("no notifier means nothing is posted", func(t *testing.T) {
		c, a, _ := rig(t)
		if text, ok := c.Publish(ctx, message("aaaaaaaa"), true); ok || !strings.Contains(text, "cannot send") || len(a.msgs) != 0 {
			t.Errorf("%q %v", text, ok)
		}
	})
	t.Run("a message every page refused is not notified", func(t *testing.T) {
		c, a, b := rig(t)
		a.refused, b.refused = "no such group", "no such group"
		s := delivered()
		c.Notify = s.send
		if text, ok := c.Publish(ctx, message("aaaaaaaa"), true); ok || !strings.Contains(text, "No notification") || len(s.got) != 0 {
			t.Errorf("%q %v", text, ok)
		}
	})
	t.Run("a page that missed it does not stop the notification", func(t *testing.T) {
		c, a, b := rig(t)
		b.down = true
		s := delivered()
		c.Notify = s.send
		if text, ok := c.Publish(ctx, message("aaaaaaaa"), true); ok || !strings.Contains(text, "Missed by") || !strings.Contains(text, "Notification sent") || len(a.msgs) != 1 || len(s.got) != 1 {
			t.Errorf("%q %v", text, ok)
		}
	})
	for status, wantOK := range map[string]bool{state.NotifyQueued: true, state.NotifyHeld: false, state.NotifyRateLimited: false, state.NotifyFailed: false} {
		t.Run(status, func(t *testing.T) {
			c, _, _ := rig(t)
			c.Notify = (&sender{rc: notify.Receipt{Status: status, Error: "why"}}).send
			m := message("aaaaaaaa")
			m.To = nil
			if text, ok := c.Publish(ctx, m, true); ok != wantOK || !strings.Contains(text, "why") {
				t.Errorf("%q %v", text, ok)
			}
		})
	}
	t.Run("a refused notification says why", func(t *testing.T) {
		c, _, _ := rig(t)
		c.Notify = (&sender{err: errors.New("too long")}).send
		m := message("aaaaaaaa")
		m.To = nil
		if text, ok := c.Publish(ctx, m, true); ok || !strings.Contains(text, "too long") {
			t.Errorf("%q %v", text, ok)
		}
	})
}

func TestNotificationTitleIsBounded(t *testing.T) {
	m := message("aaaaaaaa")
	m.To = []string{strings.Repeat("é", 400)}
	if n := notification(m); len(n.Title) > maxNotifyTitle || !utf8.ValidString(n.Title) {
		t.Errorf("%d bytes, valid %v", len(n.Title), utf8.ValidString(n.Title))
	}
}

// fakeHost is a host's POST /v1/status/notify.
func fakeHost(t *testing.T, calls *int, code int, answer string) Page {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if r.URL.Path != "/v1/status/notify" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "wrong call", http.StatusTeapot)
			return
		}
		w.WriteHeader(code)
		w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	return Page{Host: "h", URL: srv.URL}
}

func TestAskHosts(t *testing.T) {
	ctx := context.Background()
	c := &Client{Token: "tok"}
	n := notify.Message{Body: "hello"}
	var first, second int
	sent := `{"status":"delivered","route":"warn"}`
	if rc, err := c.AskHosts([]Page{fakeHost(t, &first, http.StatusForbidden, `{"error":"not allowed"}`), fakeHost(t, &second, 200, sent)})(ctx, n); err != nil || rc.Status != state.NotifyDelivered || first != 1 || second != 1 {
		t.Errorf("past a refusal: %+v %v %d %d", rc, err, first, second)
	}
	first, second = 0, 0
	if rc, err := c.AskHosts([]Page{fakeHost(t, &first, 200, `{"status":"queued"}`), fakeHost(t, &second, 200, sent)})(ctx, n); err != nil || rc.Status != state.NotifyQueued || second != 0 {
		t.Errorf("a host that queued it keeps it: %+v %v %d", rc, err, second)
	}
	first = 0
	if _, err := c.AskHosts([]Page{fakeHost(t, &first, 200, `{"status":"failed","error":"nothing took it"}`)})(ctx, n); err == nil || !strings.Contains(err.Error(), "nothing took it") {
		t.Errorf("failed: %v", err)
	}
	if _, err := c.AskHosts(nil)(ctx, n); err == nil {
		t.Error("no hosts")
	}
}

func TestCommandNotifies(t *testing.T) {
	c, a, _ := rig(t)
	s := delivered()
	c.Notify = s.send
	out := c.Command(context.Background(), "post --to none --notify yes --severity warn Back in an hour", "rootiest")
	if !strings.Contains(out, "Notification sent") || len(a.msgs) != 0 || len(s.got) != 1 || s.got[0].Body != "Back in an hour" {
		t.Errorf("%q %+v", out, s.got)
	}
	if out := c.Command(context.Background(), "post --to none hello", "rootiest"); !strings.Contains(out, "--notify yes") {
		t.Errorf("%q", out)
	}
}

func TestPostThatNotifiesWakesTheAppsAndNothingElseDoes(t *testing.T) {
	ctx := context.Background()
	c, a, b := rig(t)
	s := delivered()
	c.Notify = s.send

	c.Publish(ctx, message("plain-0001"), false)
	if a.woken+b.woken != 0 {
		t.Errorf("a post with no notification woke %d", a.woken+b.woken)
	}
	c.Publish(ctx, message("wake-00001"), true)
	if a.woken != 1 || b.woken != 1 {
		t.Errorf("woken %d and %d", a.woken, b.woken)
	}

	b.down = true
	c.Publish(ctx, message("wake-00002"), true)
	b.down = false
	if a.woken != 2 || b.woken != 1 {
		t.Fatalf("with a page down: woken %d and %d", a.woken, b.woken)
	}
	if r, err := c.Sync(ctx); err != nil || r.Copied != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	if b.woken != 1 {
		t.Errorf("the copy made by sync woke the apps: %d", b.woken)
	}
}

func TestParseUntil(t *testing.T) {
	for in, want := range map[string]time.Time{
		"3h":                        t0.Add(3 * time.Hour),
		"90m":                       t0.Add(90 * time.Minute),
		"2d":                        t0.Add(48 * time.Hour),
		"90d":                       t0.Add(MaxUntil),
		"2026-11-09T22:00:00Z":      time.Date(2026, 11, 9, 22, 0, 0, 0, time.UTC),
		"2026-11-09T17:00:00-05:00": time.Date(2026, 11, 9, 22, 0, 0, 0, time.UTC),
	} {
		if got, err := ParseUntil(in, t0); err != nil || !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("%s: %v %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "soon", "0s", "-1h", "91d", "xd", "2026-11-09T11:00:00Z", "2026-11-09 22:00"} {
		if got, err := ParseUntil(in, t0); err == nil {
			t.Errorf("%q: accepted %v", in, got)
		}
	}
}

func TestPostUntil(t *testing.T) {
	m, err := parsePost(t, "--to", "public", "--until", "3h", "Rebooting", "Atlas")
	if err != nil || !m.Until.Equal(t0.Add(3*time.Hour)) || m.Text != "Rebooting Atlas" {
		t.Fatalf("%+v %v", m, err)
	}
	if m, err = parsePost(t, "--to", "public", "hello"); err != nil || !m.Until.IsZero() {
		t.Fatalf("no --until: %+v %v", m, err)
	}
	b, _ := json.Marshal(m)
	if strings.Contains(string(b), "until") {
		t.Errorf("a message with no until sends one, which a page from before until refuses: %s", b)
	}
	for name, args := range map[string][]string{
		"until after text":  {"--to", "public", "hello", "--until", "3h"},
		"until for none":    {"--to", "none", "--notify", "yes", "--until", "3h", "hello"},
		"until in the past": {"--to", "public", "--until", "2026-11-09T11:00:00Z", "hello"},
		"until too far":     {"--to", "public", "--until", "100d", "hello"},
	} {
		if m, err := parsePost(t, args...); err == nil {
			t.Errorf("%s: accepted %+v", name, m)
		}
	}
}

// The pages get the until, a post and the list say it, and a page that missed the message gets it with its until from sync.
func TestUntilReachesThePagesAndIsShown(t *testing.T) {
	c, a, b := rig(t)
	ctx := context.Background()
	b.down = true
	m := message("m1")
	m.Until = t0.Add(3 * time.Hour)
	text, _ := ReportPost(m, c.Post(ctx, m))
	if !a.msgs["m1"].Until.Equal(m.Until) || !strings.Contains(text, "until 2026-11-09 15:00 UTC") {
		t.Fatalf("%q %+v", text, a.msgs["m1"])
	}
	b.down = false
	if _, err := c.Sync(ctx); err != nil || !b.msgs["m1"].Until.Equal(m.Until) {
		t.Fatalf("sync: %v %+v", err, b.msgs["m1"])
	}
	entries, results := c.List(ctx)
	text, ok := ReportList(entries, results, 0)
	if !ok || !strings.Contains(text, "[until 2026-11-09 15:00]") {
		t.Errorf("%v %q", ok, text)
	}
	out := c.Command(ctx, "post --to public --until 2h Back soon", "rootiest")
	if !strings.Contains(out, "until 2026-11-09 14:00 UTC") {
		t.Errorf("the command: %q", out)
	}
}

// Sync copies the title and the link of a message, and sends neither for one that has none: a page from before them refuses the field.
func TestSyncCopiesTitleAndLink(t *testing.T) {
	c, a, b := rig(t)
	m := message("m1")
	m.Title, m.Link = "Approve deploy abc1234?", "https://hermes.example.org/r/1"
	a.msgs["m1"], a.msgs["m2"] = m, message("m2")
	var bodies []string
	pass := b.srv.Config.Handler
	b.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(raw))
			r.Body = io.NopCloser(strings.NewReader(string(raw)))
		}
		pass.ServeHTTP(w, r)
	})
	if r, err := c.Sync(context.Background()); err != nil || r.Copied != 2 || len(r.Failed) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if got := b.msgs["m1"]; got.Title != m.Title || got.Link != m.Link {
		t.Errorf("%+v", got)
	}
	for _, raw := range bodies {
		if strings.Contains(raw, `"id":"m2"`) && (strings.Contains(raw, `"title"`) || strings.Contains(raw, `"link"`)) {
			t.Errorf("a message without them says so: %s", raw)
		}
	}
	if len(bodies) != 2 {
		t.Errorf("%d posts", len(bodies))
	}
}
