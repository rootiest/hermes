// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package statuspage

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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
	return &Client{Pages: []Page{{"heracles", a.srv.URL}, {"atlas", b.srv.URL}}, Token: "tok", Now: func() time.Time { return t0 }}, a, b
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
