// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/pageapi"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// fakePage is one copy of the status page: its /messages, with the token, the id rule and the strict reading of the real one.
type fakePage struct {
	mu     sync.Mutex
	msgs   map[string]pageapi.Message
	bodies []string
	calls  []string // "METHOD path"
	old    bool     // a page from before title and link
	down   bool
	hang   bool
	srv    *httptest.Server
	done   chan struct{}
}

func newFakePage(t *testing.T) *fakePage {
	f := &fakePage{msgs: map[string]pageapi.Message{}, done: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() { close(f.done); f.srv.Close() })
	return f
}

func (f *fakePage) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	refuse := func(code int, why string) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": why})
	}
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if f.hang {
		f.mu.Unlock()
		select {
		case <-f.done:
		case <-r.Context().Done():
		}
		f.mu.Lock()
		return
	}
	if f.down {
		refuse(http.StatusBadGateway, "gone")
		return
	}
	if r.Header.Get("Authorization") != "Bearer page-token-1" {
		refuse(http.StatusForbidden, "wrong token")
		return
	}
	if r.Method == http.MethodDelete {
		id := strings.TrimPrefix(r.URL.Path, "/messages/")
		if _, ok := f.msgs[id]; !ok {
			refuse(http.StatusNotFound, "no such message")
			return
		}
		f.msgs[id] = pageapi.Message{ID: id, Deleted: true}
		return
	}
	var raw map[string]json.RawMessage
	var m pageapi.Message
	b := new(strings.Builder)
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	if err := dec.Decode(&raw); err != nil {
		refuse(http.StatusBadRequest, err.Error())
		return
	}
	json.NewEncoder(b).Encode(raw)
	f.bodies = append(f.bodies, b.String())
	for k := range raw {
		if f.old && (k == "title" || k == "link") {
			refuse(http.StatusBadRequest, `reading the message: json: unknown field "`+k+`"`)
			return
		}
	}
	json.Unmarshal([]byte(b.String()), &m)
	if !pageIDRE.MatchString(m.ID) || m.Text == "" || utf8.RuneCountInString(m.Text) > 500 || utf8.RuneCountInString(m.Title) > 120 {
		refuse(http.StatusBadRequest, "not a message")
		return
	}
	if _, ok := f.msgs[m.ID]; ok {
		return // 200: it has it
	}
	f.msgs[m.ID] = m
	w.WriteHeader(http.StatusCreated)
}

func (f *fakePage) set(change func(*fakePage)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakePage) only(t *testing.T) pageapi.Message {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.msgs) != 1 {
		t.Fatalf("the page has %d messages", len(f.msgs))
	}
	for _, m := range f.msgs {
		return m
	}
	return pageapi.Message{}
}

// appRig is a host whose app notifier posts to the pages of two hosts.
func appRig(t *testing.T) (*rig, *fakePage, *fakePage) {
	t.Helper()
	pages := map[string]*fakePage{"100.64.0.2:8081": newFakePage(t), "100.64.0.3:8081": newFakePage(t)}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := &manifest.Manifest{
		Hosts:      map[string]manifest.Host{"h1": {Tailnet: "100.64.0.1"}, "heracles": {Tailnet: "100.64.0.2"}, "atlas": {Tailnet: "100.64.0.3"}},
		StatusPage: &manifest.StatusPage{Hosts: []string{"heracles", "atlas"}, Secret: "status-messages"},
		Notifiers:  map[string]manifest.Notifier{"status-app": {Kind: manifest.NotifierApp, To: []string{"admins"}}, "n": ntfyN("")},
		Notifications: &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{
			"deploy-app": {Notifiers: manifest.Steps("status-app")}, "deploy-ntfy": {Notifiers: manifest.Steps("n")}, "both": {Notifiers: manifest.Steps("status-app", "n"), Deliver: manifest.DeliverAll}}},
	}
	r := &rig{t: t, sink: NewSink(), db: db, now: t0}
	if r.e, err = New(Config{Manifest: m, Self: "h1", Secrets: &Secrets{Notifiers: map[string]string{"status-messages": "page-token-1"}}, Store: db}); err != nil {
		t.Fatal(err)
	}
	r.e.Now = func() time.Time { return r.now }
	r.e.Relay = false
	r.e.Adapters["n"] = r.sink.Adapter("n")
	var d net.Dialer
	r.e.Client = &http.Client{Timeout: attemptTimeout, Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if p := pages[addr]; p != nil {
			addr = p.srv.Listener.Addr().String()
		}
		return d.DialContext(ctx, network, addr)
	}}}
	return r, pages["100.64.0.2:8081"], pages["100.64.0.3:8081"]
}

const askID = "deploy-ask-0123456789abcdef0123456789abcdef-app"

// The message a page gets: what the app shows, the link apart from the text, and an end.
func TestAppPostsToEveryPage(t *testing.T) {
	r, a, b := appRig(t)
	link := "https://hermes.rootiest.dev/r/abc"
	rc := r.send(Message{ID: askID, Route: "deploy-app", Source: "h1/release", Severity: "warn", Title: "Approve deploy abc1234?", Body: "To atlas, heracles.\nExpires 12:10 UTC.\n" + link,
		Link: link, LinkLabel: "Open the approval page", Until: t0.Add(10 * time.Minute), NoQueue: true})
	if rc.Status != state.NotifyDelivered || rc.Error != "" || len(rc.Attempts) != 2 || rc.Attempts[0].Endpoint != "http://100.64.0.2:8081" || !rc.Attempts[0].OK || !rc.Attempts[1].OK || rc.Attempts[1].Notifier != "status-app" {
		t.Fatalf("one attempt is recorded per page: %+v", rc)
	}
	got := a.only(t)
	if got.ID != askID || !got.At.Equal(t0) || !slices.Equal(got.To, []string{"admins"}) || got.Severity != "warn" || got.Title != "Approve deploy abc1234?" || got.Text != "To atlas, heracles. Expires 12:10 UTC." ||
		got.Link != link || got.By != "h1/release" || !got.Wake || !got.Until.Equal(t0.Add(10*time.Minute)) {
		t.Errorf("%+v", got)
	}
	if a.bodies[0] != b.bodies[0] {
		t.Errorf("the pages hold different messages:\n%s%s", a.bodies[0], b.bodies[0])
	}
}

func TestAppMessageFitsThePage(t *testing.T) {
	a := &AppAdapter{To: []string{"public"}, At: t0.Add(300 * time.Millisecond)}
	// no link and no end: it leaves the page by itself after six hours, and a page older than title and link is sent neither when there is neither
	m := a.message(Message{ID: "h1-0123456789", Severity: "info", Body: "just\ta\nbody\x00 with\x1b[1m control"})
	b, _ := json.Marshal(m)
	if m.Text != "just a body with [1m control" || !m.At.Equal(t0) || !m.Until.Equal(t0.Add(6*time.Hour)) || strings.Contains(string(b), `"title"`) || strings.Contains(string(b), `"link"`) {
		t.Errorf("%s", b)
	}
	// no body: the title is the text too
	if m := a.message(Message{Title: "Deploy done"}); m.Text != "Deploy done" || m.Title != "Deploy done" {
		t.Errorf("%+v", m)
	}
	// nothing but the link: a page takes no message without a text
	if m := a.message(Message{Body: "https://h.example.org/x", Link: "https://h.example.org/x"}); m.Text != "Open the page" {
		t.Errorf("%+v", m)
	}
	// too long: cut in characters, with an ellipsis
	m = a.message(Message{Title: strings.Repeat("é", 200), Body: strings.Repeat("ü", 600)})
	if utf8.RuneCountInString(m.Title) != 120 || utf8.RuneCountInString(m.Text) != 500 || !strings.HasSuffix(m.Title, "é…") || !strings.HasSuffix(m.Text, "ü…") {
		t.Errorf("%d %d", utf8.RuneCountInString(m.Title), utf8.RuneCountInString(m.Text))
	}
	if m = a.message(Message{Body: strings.Repeat("ü", 500)}); m.Text != strings.Repeat("ü", 500) {
		t.Error("a text that fits is not cut")
	}
}

func TestAppIDFitsThePageAndStaysTheSame(t *testing.T) {
	for _, id := range []string{askID, "h1-0123456789abcdef0123456789abcdef", "12345678"} {
		if pageID(id) != id {
			t.Errorf("%q was changed to %q", id, pageID(id))
		}
	}
	for _, id := range []string{"short", "a.dotted.name-0123456789", strings.Repeat("x", 65), "", "with space 123"} {
		if got := pageID(id); got == id || !pageIDRE.MatchString(got) || got != pageID(id) || got == pageID(id+"x") {
			t.Errorf("%q became %q", id, got)
		}
	}
}

func TestAppIsTakenWhenOnePageTookIt(t *testing.T) {
	r, a, b := appRig(t)
	a.set(func(f *fakePage) { f.old = true })
	rc := r.send(Message{Route: "deploy-app", Title: "Deploy done", Body: "4 hosts", Severity: "notice"})
	if rc.Status != state.NotifyDelivered || rc.Error != `status-app: heracles: reading the message: json: unknown field "title"` || rc.Attempts[0].OK || !rc.Attempts[1].OK {
		t.Fatalf("%+v", rc)
	}
	b.only(t)
	// under all the page that missed it is named too, and the next notifier still gets the message
	rc = r.send(Message{Route: "both", Title: "again", Body: "x"})
	if rc.Status != state.NotifyDelivered || !strings.HasPrefix(rc.Error, "status-app: heracles: ") || len(r.sink.Deliveries()) != 1 {
		t.Errorf("%+v", rc)
	}
	// no page: not taken, with every page's reason
	b.set(func(f *fakePage) { f.down = true })
	rc = r.send(Message{Route: "deploy-app", Title: "Deploy done", Body: "x", NoQueue: true})
	if rc.Status != state.NotifyFailed || !strings.Contains(rc.Error, `heracles: reading the message`) || !strings.Contains(rc.Error, "atlas: gone") {
		t.Errorf("%+v", rc)
	}
}

// A page that has the message says 200, and it is on that page: what the page's id is for.
func TestAppPageThatHasTheMessageTookIt(t *testing.T) {
	r, a, _ := appRig(t)
	a.msgs["peer-0123456789"] = pageapi.Message{ID: "peer-0123456789", Text: "from another host"}
	rc := r.send(Message{ID: "peer-0123456789", Relay: true, Route: "deploy-app", Body: "x"})
	if rc.Status != state.NotifyDelivered || rc.Error != "" || !rc.Attempts[0].OK {
		t.Errorf("%+v", rc)
	}
}

// A page that hangs holds up neither the other page nor the next notifier.
func TestAppPageThatHangs(t *testing.T) {
	r, a, b := appRig(t)
	a.set(func(f *fakePage) { f.hang = true })
	b.set(func(f *fakePage) { f.hang = true })
	r.e.Timeout = time.Second
	rc := r.send(Message{Route: "both", Body: "x", Severity: "notice"})
	if rc.Status != state.NotifyDelivered || len(r.sink.Deliveries()) != 1 || !strings.Contains(rc.Error, "heracles: ") || !strings.Contains(rc.Error, "atlas: ") {
		t.Errorf("%+v", rc)
	}
}

func TestAppSecretIsTheStatusPages(t *testing.T) {
	r, a, b := appRig(t)
	if got := r.e.Check(context.Background(), false); len(got) != 3 || got[1].Notifier != "status-app" || got[1].Status != "configured" || got[1].Kind != "app" || got[2].Endpoint != "http://100.64.0.3:8081" {
		t.Errorf("one entry per page: %+v", got)
	}
	b.set(func(f *fakePage) { f.down = true })
	got := r.e.Check(context.Background(), true)
	if got[1].Status != "ok" || got[2].Status != "fail" || got[2].Error != "gone" {
		t.Errorf("%+v", got)
	}
	// the probe goes the whole way to the phone, and leaves the page by itself
	if m := a.only(t); !m.Wake || !m.Until.Equal(t0.Add(5*time.Minute)) || m.Severity != "info" {
		t.Errorf("%+v", m)
	}
	if err := r.e.Reload(&Secrets{Notifiers: map[string]string{"other": "something"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := r.e.Check(context.Background(), true); got[1].Status != "fail" || !strings.Contains(got[1].Error, `no secret "status-messages"`) {
		t.Errorf("a host without the token: %+v", got)
	}
	if err := r.e.Withdraw(context.Background(), "deploy-app", askID); err == nil || !strings.Contains(err.Error(), `no secret "status-messages"`) {
		t.Errorf("%v", err)
	}
}

func TestWithdraw(t *testing.T) {
	r, a, b := appRig(t)
	r.send(Message{ID: askID, Route: "deploy-app", Body: "x"})
	r.send(Message{ID: "a.b", Route: "deploy-app", Body: "x"}) // under an id made from its own
	ctx := context.Background()
	b.set(func(f *fakePage) { delete(f.msgs, askID) }) // never had it: no error
	for _, id := range []string{askID, "a.b"} {
		if err := r.e.Withdraw(ctx, "deploy-app", id); err != nil {
			t.Fatal(err)
		}
		if !a.msgs[pageID(id)].Deleted {
			t.Errorf("%s is still on the page: %+v", id, a.msgs)
		}
	}
	if !b.msgs[pageID("a.b")].Deleted {
		t.Error("every page is asked")
	}
	// a page that cannot be asked is named; the other one still does it
	r.send(Message{ID: askID + "2", Route: "both", Body: "x"})
	a.set(func(f *fakePage) { f.down = true })
	if err := r.e.Withdraw(ctx, "both", askID+"2"); err == nil || err.Error() != "status-app: heracles: gone" || !b.msgs[askID+"2"].Deleted {
		t.Errorf("%v", err)
	}
	// a notifier that cannot take a message back is left out, and a route that is not there is said
	calls := len(a.calls)
	if err := r.e.Withdraw(ctx, "deploy-ntfy", askID); err != nil || len(a.calls) != calls {
		t.Errorf("%v", err)
	}
	if err := r.e.Withdraw(ctx, "nowhere", askID); err == nil || !strings.Contains(err.Error(), `unknown route "nowhere"`) {
		t.Errorf("%v", err)
	}
}

// Whatever a page answers, its token is in no error, attempt or log line.
func TestAppErrorsNeverHoldTheToken(t *testing.T) {
	r, a, b := appRig(t)
	for _, f := range []*fakePage{a, b} {
		f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]string{"error": "not my token: " + req.Header.Get("Authorization")})
		})
	}
	rc := r.send(Message{Route: "deploy-app", Body: "x"})
	said, _ := json.Marshal([]any{rc, r.row(rc.ID), r.e.Check(context.Background(), true), r.e.Withdraw(context.Background(), "deploy-app", askID).Error()})
	if strings.Contains(string(said), "page-token-1") || strings.Count(string(said), "not my token: Bearer [redacted]") < 6 {
		t.Errorf("%s", said)
	}
}

// A host that sends for another one answers while that host still waits, also when one page says nothing: the other page has the message.
func TestAppRelayAnswersInTimeWithAPageThatHangs(t *testing.T) {
	r, a, b := appRig(t)
	a.set(func(f *fakePage) { f.hang = true })
	r.e.RelayTimeout = time.Second
	start := time.Now()
	rc := r.send(Message{ID: "peer-0123456789", Relay: true, Route: "deploy-app", Body: "x"})
	if took := time.Since(start); took >= r.e.RelayTimeout {
		t.Errorf("the host that asked has given up: %s", took)
	}
	if rc.Status != state.NotifyDelivered || !strings.HasPrefix(rc.Error, "status-app: heracles: ") {
		t.Errorf("%+v", rc)
	}
	b.only(t)
}
