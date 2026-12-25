// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type caller struct{ id Identity }

func (w caller) Identify(*http.Request) (Identity, bool) { return w.id, w.id.Name != "" }

func host(name string) caller   { return caller{Identity{Name: name, Kind: "host"}} }
func device(name string) caller { return caller{Identity{Name: name, Kind: "device"}} }

type fakeNotifier struct {
	got []notify.Message
	rc  notify.Receipt
	err error
}

func (f *fakeNotifier) Send(_ context.Context, m notify.Message) (notify.Receipt, error) {
	f.got = append(f.got, m)
	return f.rc, f.err
}

func post(s *Server, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestOnlyAHostMayPostANotification(t *testing.T) {
	f := &fakeNotifier{rc: notify.Receipt{Status: state.NotifyDelivered}}
	body := `{"body":"x"}`
	for name, auth := range map[string]Authorizer{"a device": device("laptop"), "the owner's phone": device("phone"), "an unknown caller": denyAll{}} {
		s := newServer(t, auth, false)
		s.Notify = f
		if rec := post(s, body); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	s := newServer(t, host("beta"), false) // a host, but this one has no notifiers
	if rec := post(s, body); rec.Code != http.StatusForbidden {
		t.Errorf("no notifiers here: %d", rec.Code)
	}
	if len(f.got) != 0 {
		t.Error("nothing was sent for a refused caller")
	}
	s.Notify = f
	if rec := post(s, body); rec.Code != http.StatusOK {
		t.Errorf("a host: %d %s", rec.Code, rec.Body)
	}
}

func TestTheSourceIsPinnedToTheCaller(t *testing.T) {
	for claimed, want := range map[string]string{"": "beta", "beta": "beta", "alpha": "beta/alpha", "alpha/failover": "beta/failover", "beta/failover": "beta/failover",
		"alpha/": "beta", "  failover ": "beta/failover", "a/b/c": "beta/b/c"} {
		f := &fakeNotifier{rc: notify.Receipt{Status: state.NotifyDelivered}}
		s := newServer(t, host("beta"), false)
		s.Notify = f
		j, _ := json.Marshal(notify.Message{Body: "x", Source: claimed})
		post(s, string(j))
		if len(f.got) != 1 || f.got[0].Source != want {
			t.Errorf("claimed %q: %+v, want %q", claimed, f.got, want)
		}
	}
}

func TestOnlyARelayBringsAnIdAndItMustLookRight(t *testing.T) {
	f := &fakeNotifier{rc: notify.Receipt{Status: state.NotifyDelivered}}
	s := newServer(t, host("beta"), false)
	s.Notify = f
	if rec := post(s, `{"body":"x","relay":true}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "id") {
		t.Errorf("a relay without an id: %d %s", rec.Code, rec.Body)
	}
	for _, id := range []string{"short", "has spaces in it", strings.Repeat("a", 101), "semi;colon-12345"} {
		if rec := post(s, `{"body":"x","relay":true,"id":"`+id+`"}`); rec.Code != http.StatusBadRequest {
			t.Errorf("id %q: %d", id, rec.Code)
		}
	}
	if len(f.got) != 0 {
		t.Fatal("none of those was sent")
	}
	if rec := post(s, `{"body":"x","relay":true,"id":"alpha-0123456789abcdef"}`); rec.Code != http.StatusOK || f.got[0].ID != "alpha-0123456789abcdef" || !f.got[0].Relay {
		t.Errorf("a good relay: %d %+v", rec.Code, f.got)
	}
	// a host's own message is not given the id a caller chose: it is made here
	f.got = nil
	post(s, `{"body":"x","id":"alpha-0123456789abcdef"}`)
	if f.got[0].ID != "" || f.got[0].Relay {
		t.Errorf("%+v", f.got[0])
	}
}

func TestTheStatusCodeSaysWhatBecameOfTheMessage(t *testing.T) {
	for status, want := range map[string]int{state.NotifyDelivered: 200, state.NotifySuppressed: 200, state.NotifyQueued: 202, state.NotifyRateLimited: 429, state.NotifyFailed: 502} {
		f := &fakeNotifier{rc: notify.Receipt{Status: status, Route: "warn"}}
		s := newServer(t, host("beta"), false)
		s.Notify = f
		rec := post(s, `{"body":"x"}`)
		var rc notify.Receipt
		if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &rc) != nil || rc.Status != status || rc.Route != "warn" {
			t.Errorf("%s: %d %s", status, rec.Code, rec.Body)
		}
	}
	f := &fakeNotifier{err: errors.New("unknown severity \"x\"")}
	s := newServer(t, host("beta"), false)
	s.Notify = f
	if rec := post(s, `{"body":"x"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown severity") {
		t.Errorf("an invalid message: %d %s", rec.Code, rec.Body)
	}
}

func TestMalformedPostsAreRefusedBeforeAnythingIsSent(t *testing.T) {
	f := &fakeNotifier{rc: notify.Receipt{Status: state.NotifyDelivered}}
	s := newServer(t, host("beta"), false)
	s.Notify = f
	for name, body := range map[string]string{
		"not JSON":         `hello`,
		"empty":            ``,
		"an unknown field": `{"body":"x","priority":5}`,
		"a wrong type":     `{"body":5}`,
		"two values":       `{"body":"x"}{"body":"y"}`,
		"trailing junk":    `{"body":"x"} nope`,
	} {
		if rec := post(s, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	big := `{"body":"` + strings.Repeat("x", maxNotifyBody) + `"}`
	if rec := post(s, big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: %d", rec.Code)
	}
	if len(f.got) != 0 {
		t.Errorf("sent %d", len(f.got))
	}
}

func TestAHostIsLimitedToAPostASecondOnAverage(t *testing.T) {
	f := &fakeNotifier{rc: notify.Receipt{Status: state.NotifyDelivered}}
	s := newServer(t, host("beta"), false)
	s.Notify = f
	for i := 0; i < notifyPerMinute; i++ {
		if rec := post(s, `{"body":"x"}`); rec.Code != http.StatusOK {
			t.Fatalf("%d: %d", i, rec.Code)
		}
	}
	if rec := post(s, `{"body":"x"}`); rec.Code != http.StatusTooManyRequests || len(f.got) != notifyPerMinute {
		t.Errorf("over the limit: %d, %d sent", rec.Code, len(f.got))
	}
	// another host has its own allowance
	s.Auth = host("gamma")
	if rec := post(s, `{"body":"x"}`); rec.Code != http.StatusOK {
		t.Errorf("another host: %d", rec.Code)
	}
}

func TestTheLimitWindowRolls(t *testing.T) {
	var l notifyLimiter
	t0 := time.Unix(1_700_000_000, 0)
	for i := 0; i < notifyPerMinute; i++ {
		if !l.allow("h", t0) {
			t.Fatal(i)
		}
	}
	if l.allow("h", t0.Add(59*time.Second)) {
		t.Error("still the same minute")
	}
	if !l.allow("h", t0.Add(time.Minute)) {
		t.Error("a new minute")
	}
}

// engines wires real engines to real handlers: what the relay actually does between two hosts.
func twoHosts(t *testing.T) (a, b *notify.Engine, sa, sb *notify.Sink, da, db *state.DB, tick func(time.Duration)) {
	t.Helper()
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	mk := func(self string) (*notify.Engine, *notify.Sink, *state.DB) {
		d, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		m := &manifest.Manifest{Hosts: map[string]manifest.Host{"a": {Tailnet: "127.0.0.1"}, "b": {Tailnet: "127.0.0.1"}},
			Notifiers: map[string]manifest.Notifier{"n": {Kind: manifest.NotifierNtfy, Topic: "t", Endpoints: []string{"http://" + self}}}}
		e, err := notify.New(notify.Config{Manifest: m, Self: self, Store: d})
		if err != nil {
			t.Fatal(err)
		}
		e.Now = func() time.Time { return now }
		e.RelayTimeout = time.Second
		s := notify.NewSink()
		e.Adapters["n"] = s.Adapter("n")
		return e, s, d
	}
	a, sa, da = mk("a")
	b, sb, db = mk("b")
	serve := func(e *notify.Engine, caller string) int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: (&Server{Auth: host(caller), Notify: e}).Handler()}
		go srv.Serve(ln)
		t.Cleanup(func() { srv.Close() })
		return ln.Addr().(*net.TCPAddr).Port
	}
	// a's relay asks b (the caller b sees is a), and b's asks a
	b.APIPort = serve(a, "b")
	a.APIPort = serve(b, "a")
	return a, b, sa, sb, da, db, func(d time.Duration) { now = now.Add(d) }
}

// The message a host could not send is relayed through the real handler, with the origin's id and source, and sent by the other host.
func TestARelayThroughTheRealHandlerIsSentByTheOtherHost(t *testing.T) {
	a, _, sa, sb, da, db, _ := twoHosts(t)
	sa.Fail("*", errors.New("a is cut off"))
	rc, err := a.Send(context.Background(), notify.Message{Severity: "critical", Source: "a/failover", Title: "down", Body: "x", Key: "k"})
	if err != nil || rc.Status != state.NotifyDelivered || len(rc.Attempts) != 2 || rc.Attempts[1].Notifier != "relay:b" {
		t.Fatalf("%+v %v", rc, err)
	}
	d := sb.Deliveries()
	if len(d) != 1 || d[0].Message.Source != "a/failover" || d[0].Message.Severity != "critical" || d[0].Message.Title != "down" || !d[0].Message.Relay {
		t.Fatalf("b sent it: %+v", d)
	}
	mine, _ := da.Notifications(context.Background(), 5)
	theirs, _ := db.Notifications(context.Background(), 5)
	if len(mine) != 1 || len(theirs) != 1 || mine[0].OriginID == "" || mine[0].OriginID != theirs[0].OriginID || theirs[0].Status != state.NotifyDelivered {
		t.Errorf("both log it under one id: %+v %+v", mine, theirs)
	}
}

// With every channel down on both hosts one message used to become 256 copies on each after eight rounds, all delivered when a channel came back.
func TestEveryChannelDownOnBothHostsKeepsOneMessageOnOneHost(t *testing.T) {
	a, b, sa, sb, da, db, tick := twoHosts(t)
	sa.Fail("*", errors.New("down"))
	sb.Fail("*", errors.New("down"))
	if rc, _ := a.Send(context.Background(), notify.Message{Title: "disk full", Body: "one alert", Severity: "critical"}); rc.Status != state.NotifyQueued {
		t.Fatalf("%+v", rc)
	}
	count := func(d *state.DB) (all, queued int) {
		msgs, _ := d.Notifications(context.Background(), 100000)
		for _, m := range msgs {
			if m.Status == state.NotifyQueued {
				queued++
			}
		}
		return len(msgs), queued
	}
	for round := 1; round <= 12; round++ {
		tick(10 * time.Minute)
		a.Drain(context.Background())
		b.Drain(context.Background())
		if all, q := count(da); all != 1 || q != 1 {
			t.Fatalf("round %d: a holds %d messages, %d queued", round, all, q)
		}
		if all, _ := count(db); all != 0 {
			t.Fatalf("round %d: b holds %d", round, all)
		}
	}
	sb.Fail("*", nil) // a channel comes back on b
	for i := 0; i < 3; i++ {
		tick(10 * time.Minute)
		a.Drain(context.Background())
		b.Drain(context.Background())
	}
	if n := len(sa.Deliveries()) + len(sb.Deliveries()); n != 1 {
		t.Errorf("delivered %d times", n)
	}
	if _, q := count(da); q != 0 {
		t.Errorf("%d still queued", q)
	}
}

// The link and the end of a message reach the host that sends it for another.
func TestARelayCarriesTheLinkAndTheEnd(t *testing.T) {
	a, _, sa, sb, _, _, _ := twoHosts(t)
	sa.Fail("*", errors.New("a is cut off"))
	until := time.Date(2026, 10, 18, 12, 10, 0, 0, time.UTC)
	rc, err := a.Send(context.Background(), notify.Message{Body: "x", Link: "https://hermes.example.org/r/1", LinkLabel: "Open it", Until: until, NoQueue: true})
	if err != nil || rc.Status != state.NotifyDelivered {
		t.Fatalf("%+v %v", rc, err)
	}
	if d := sb.Deliveries(); len(d) != 1 || d[0].Message.Link != "https://hermes.example.org/r/1" || d[0].Message.LinkLabel != "Open it" || !d[0].Message.Until.Equal(until) {
		t.Fatalf("%+v", d)
	}
}
