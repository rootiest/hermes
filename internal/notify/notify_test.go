// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var t0 = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

type rig struct {
	t    *testing.T
	e    *Engine
	sink *Sink
	db   *state.DB
	now  time.Time
}

// newRig builds an engine over the given notifiers and policy with every notifier backed by one Sink and a fake clock.
func newRig(t *testing.T, notifiers map[string]manifest.Notifier, policy *manifest.Notifications) *rig {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {Tailnet: "100.64.0.1"}}, Notifiers: notifiers, Notifications: policy}
	r := &rig{t: t, sink: NewSink(), db: db, now: t0}
	e, err := New(Config{Manifest: m, Self: "h1", Secrets: &Secrets{Notifiers: map[string]string{"tok": "tk_secret_value"}}, Store: db})
	if err != nil {
		t.Fatal(err)
	}
	e.Now = func() time.Time { return r.now }
	for id := range notifiers {
		e.Adapters[id] = r.sink.Adapter(id)
	}
	r.e = e
	return r
}

func ntfyN(secret string, endpoints ...string) manifest.Notifier {
	if len(endpoints) == 0 {
		endpoints = []string{"http://sink"}
	}
	return manifest.Notifier{Kind: manifest.NotifierNtfy, Topic: "alerts", Endpoints: endpoints, Secret: secret}
}

func (r *rig) send(m Message) Receipt {
	r.t.Helper()
	rc, err := r.e.Send(context.Background(), m)
	if err != nil {
		r.t.Fatalf("send: %v", err)
	}
	return rc
}

func TestTheLadderIsOrderedAndFitsNtfy(t *testing.T) {
	prev := 0
	for _, s := range manifest.Severities {
		if s.Rank <= prev {
			t.Errorf("%s: ranks must rise, %d after %d", s.Name, s.Rank, prev)
		}
		if s.NtfyPriority < 1 || s.NtfyPriority > 5 {
			t.Errorf("%s: ntfy priority %d", s.Name, s.NtfyPriority)
		}
		prev = s.Rank
	}
	want := []string{"info", "notice", "warn", "critical"}
	if got := manifest.SeverityNames(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ladder %v", got)
	}
	if _, ok := manifest.SeverityByName("urgent"); ok {
		t.Error("urgent is ntfy's word for the top step, not a step of ours")
	}
}

func TestAMessageMustBeValid(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	for name, m := range map[string]Message{
		"empty":            {},
		"blank":            {Title: " ", Body: "\n"},
		"unknown severity": {Body: "x", Severity: "urgent"},
		"body too long":    {Body: strings.Repeat("x", maxBody+1)},
		"title too long":   {Title: strings.Repeat("x", maxTitle+1), Body: "x"},
	} {
		if _, err := r.e.Send(context.Background(), m); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	_, err := r.e.Send(context.Background(), Message{Body: "x", Severity: "fatal"})
	if err == nil || !strings.Contains(err.Error(), "info, notice, warn, critical") {
		t.Errorf("the error names the ladder: %v", err)
	}
	if len(r.sink.Deliveries()) != 0 {
		t.Error("an invalid message is never sent")
	}
	rc := r.send(Message{Body: "x"})
	if rc.Status != state.NotifyDelivered || r.sink.Deliveries()[0].Message.Severity != "info" || r.sink.Deliveries()[0].Message.Source != "h1" {
		t.Errorf("defaults: %+v %+v", rc, r.sink.Deliveries())
	}
}

func TestRoutes(t *testing.T) {
	notifiers := map[string]manifest.Notifier{"a": ntfyN(""), "b": ntfyN(""), "c": ntfyN("")}
	route := func(ns ...string) manifest.NotifyRoute { return manifest.NotifyRoute{Notifiers: manifest.Steps(ns...)} }
	pick := func(policy *manifest.Notifications, requested, sev string) (string, manifest.NotifyRoute, error) {
		r := newRig(t, notifiers, policy)
		s, _ := manifest.SeverityByName(sev)
		return r.e.resolveRoute(requested, s)
	}
	// no routes: one route over every notifier, in name order; critical goes to all of them
	name, r, err := pick(nil, "", "warn")
	if err != nil || name != "default" || strings.Join(r.NotifierIDs(), "") != "abc" || r.Deliver != manifest.DeliverFirst {
		t.Errorf("default: %s %+v %v", name, r, err)
	}
	if _, r, _ = pick(nil, "", "critical"); r.Deliver != manifest.DeliverAll {
		t.Errorf("critical defaults to all: %+v", r)
	}
	// a severity with a route of its own
	p := &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"info": route("a"), "warn": route("b"), "critical": route("c")}}
	for sev, want := range map[string]string{"info": "info", "warn": "warn", "critical": "critical"} {
		if got, _, _ := pick(p, "", sev); got != want {
			t.Errorf("%s -> %s", sev, got)
		}
	}
	// no route of its own: the nearest higher one, so it is never quieter than meant
	if got, _, _ := pick(p, "", "notice"); got != "warn" {
		t.Errorf("notice falls up to warn, got %s", got)
	}
	// nothing higher: the nearest lower
	p2 := &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"info": route("a"), "notice": route("b")}}
	if got, _, _ := pick(p2, "", "critical"); got != "notice" {
		t.Errorf("critical with only lower routes uses the nearest, got %s", got)
	}
	// named routes
	p3 := &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"maintenance": route("b"), "warn": route("a")}}
	if got, rr, err := pick(p3, "maintenance", "info"); err != nil || got != "maintenance" || rr.NotifierIDs()[0] != "b" {
		t.Errorf("named: %s %+v %v", got, rr, err)
	}
	if _, _, err := pick(p3, "nope", "info"); err == nil {
		t.Error("an unknown route is an error")
	}
	// only custom names: a severity without its own route cannot be served
	p4 := &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"maintenance": route("b")}}
	if _, _, err := pick(p4, "", "info"); err == nil || !strings.Contains(err.Error(), "--route") {
		t.Errorf("no route for the severity: %v", err)
	}
	// no notifiers at all
	if _, _, err := newRig(t, nil, nil).e.resolveRoute("", manifest.Severities[0]); err == nil {
		t.Error("no notifiers is an error")
	}
}

func TestEndpointFailoverAndDeliverModes(t *testing.T) {
	notifiers := map[string]manifest.Notifier{"one": ntfyN("", "http://one-a", "http://one-b"), "two": ntfyN("", "http://two-a")}
	policy := func(deliver string) *manifest.Notifications {
		return &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"info": {Notifiers: manifest.Steps("one", "two"), Deliver: deliver}}}
	}
	// first: the first endpoint that takes it wins, and nothing else is tried
	r := newRig(t, notifiers, policy("first"))
	r.sink.Fail("http://one-a", errors.New("refused"))
	rc := r.send(Message{Body: "x"})
	d := r.sink.Deliveries()
	if rc.Status != state.NotifyDelivered || len(d) != 1 || d[0].Endpoint != "http://one-b" || len(rc.Attempts) != 2 || rc.Attempts[0].OK || !rc.Attempts[1].OK {
		t.Fatalf("endpoint failover: %+v %+v", rc, d)
	}
	// first: a notifier whose endpoints all fail hands over to the next notifier
	r = newRig(t, notifiers, policy("first"))
	r.sink.Fail("http://one-a", errors.New("refused"))
	r.sink.Fail("http://one-b", errors.New("refused"))
	rc = r.send(Message{Body: "x"})
	if d := r.sink.Deliveries(); rc.Status != state.NotifyDelivered || len(d) != 1 || d[0].Notifier != "two" {
		t.Fatalf("channel fallback: %+v %+v", rc, d)
	}
	// all: every notifier gets it; delivered when at least one took it, the error naming the one that did not
	r = newRig(t, notifiers, policy("all"))
	r.sink.Fail("http://two-a", errors.New("down"))
	rc = r.send(Message{Body: "x"})
	if d := r.sink.Deliveries(); rc.Status != state.NotifyDelivered || len(d) != 1 || d[0].Notifier != "one" || !strings.Contains(rc.Error, "two: down") {
		t.Fatalf("deliver all, one down: %+v %+v", rc, d)
	}
	if got, _ := r.db.Notifications(context.Background(), 1); got[0].LastError == "" || got[0].Status != state.NotifyDelivered {
		t.Errorf("the log keeps who did not take it: %+v", got)
	}
	// everything down: failed, and the log says why
	r = newRig(t, notifiers, policy("all"))
	r.sink.Fail("*", errors.New("network is unreachable"))
	rc = r.send(Message{Body: "x"})
	if rc.Status != state.NotifyQueued || !strings.Contains(rc.Error, "one: network is unreachable") || !strings.Contains(rc.Error, "two: network is unreachable") {
		t.Fatalf("all down: %+v", rc)
	}
	got, _ := r.db.Notifications(context.Background(), 1)
	if got[0].Status != state.NotifyQueued || len(got[0].Attempts) != 3 {
		t.Errorf("log of a failure: %+v", got[0])
	}
}

func TestAMissingSecretIsReportedNotSkippedSilently(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("absent")}, nil)
	rc := r.send(Message{Body: "x"})
	if rc.Status != state.NotifyQueued || !strings.Contains(rc.Error, `no secret "absent"`) || len(r.sink.Deliveries()) != 0 {
		t.Errorf("%+v", rc)
	}
}

func TestDedupeBySeverityAndKey(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, &manifest.Notifications{Dedupe: &manifest.NotifyDedupe{Window: "30m"}})
	first := r.send(Message{Key: "caddy-sync", Severity: "warn", Body: "failed"})
	if first.Status != state.NotifyDelivered {
		t.Fatal(first)
	}
	r.now = r.now.Add(5 * time.Minute)
	dup := r.send(Message{Key: "caddy-sync", Severity: "warn", Body: "failed again"})
	if dup.Status != state.NotifySuppressed || dup.SuppressedBy != first.ID || dup.SuppressedCount != 1 || len(r.sink.Deliveries()) != 1 {
		t.Fatalf("a duplicate is suppressed: %+v", dup)
	}
	if dup2 := r.send(Message{Key: "caddy-sync", Severity: "warn", Body: "and again"}); dup2.SuppressedCount != 2 {
		t.Errorf("the count goes up: %+v", dup2)
	}
	// a different severity under the same key always goes through: the recovery, and an escalation
	for _, sev := range []string{"notice", "critical"} {
		if rc := r.send(Message{Key: "caddy-sync", Severity: sev, Body: sev}); rc.Status != state.NotifyDelivered {
			t.Errorf("%s under the same key is not a duplicate: %+v", sev, rc)
		}
	}
	// another key, no key, and an explicit --no-dedupe
	for name, m := range map[string]Message{"other key": {Key: "other", Severity: "warn", Body: "x"}, "no key": {Severity: "warn", Body: "x"},
		"no-dedupe": {Key: "caddy-sync", Severity: "warn", Body: "x", NoDedupe: true}} {
		if rc := r.send(m); rc.Status != state.NotifyDelivered {
			t.Errorf("%s: %+v", name, rc)
		}
	}
	// the window ends
	r.now = t0.Add(36 * time.Minute)
	if rc := r.send(Message{Key: "caddy-sync", Severity: "warn", Body: "later"}); rc.Status != state.NotifyDelivered {
		t.Errorf("after the window: %+v", rc)
	}
	// the log has the suppressed ones, and the delivered message shows the count
	log, _ := r.db.Notifications(context.Background(), 50)
	suppressed := 0
	for _, m := range log {
		if m.Status == state.NotifySuppressed {
			suppressed++
		}
		if m.ID == first.ID && m.SuppressedCount != 2 {
			t.Errorf("the first message counts what it suppressed: %+v", m)
		}
	}
	if suppressed != 2 {
		t.Errorf("suppressed rows %d", suppressed)
	}
}

func TestAQueuedMessageSuppressesItsDuplicatesUntilItIsSent(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, nil)
	r.e.Relay = false
	r.sink.Fail("*", errors.New("down"))
	first := r.send(Message{Key: "k", Severity: "warn", Body: "x"})
	if first.Status != state.NotifyQueued {
		t.Fatal(first)
	}
	// a flapping alert must not fill the outbox: the one that is waiting stands for the rest
	for i := 0; i < 3; i++ {
		r.now = r.now.Add(time.Minute)
		if rc := r.send(Message{Key: "k", Severity: "warn", Body: "again"}); rc.Status != state.NotifySuppressed || rc.SuppressedBy != first.ID {
			t.Fatalf("%d: %+v", i, rc)
		}
	}
	if q, _ := r.db.DueOutbox(context.Background(), r.now.Add(time.Hour), 100); len(q) != 1 {
		t.Errorf("one queued message, not %d", len(q))
	}
	// a different severity under the key still goes through (and is queued too)
	if rc := r.send(Message{Key: "k", Severity: "critical", Body: "worse"}); rc.Status != state.NotifyQueued {
		t.Errorf("%+v", rc)
	}
}

func TestWithoutALogAMessageNoNotifierTookIsFailedNotQueued(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, nil)
	r.e.Store, r.e.Relay = nil, false
	r.sink.Fail("*", errors.New("down"))
	if rc := r.send(Message{Body: "x"}); rc.Status != state.NotifyFailed || !strings.Contains(rc.Error, "n: down") {
		t.Errorf("there is nowhere to keep it: %+v", rc)
	}
}

func TestRateLimitsAndTheCriticalBypass(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")},
		&manifest.Notifications{Rate: &manifest.NotifyRate{PerKey: "2/10m", Global: "4/10m"}, Dedupe: &manifest.NotifyDedupe{Window: "1s"}})
	for i := 0; i < 2; i++ {
		r.now = r.now.Add(2 * time.Second)
		if rc := r.send(Message{Key: "k", Body: "x"}); rc.Status != state.NotifyDelivered {
			t.Fatalf("%d: %+v", i, rc)
		}
	}
	r.now = r.now.Add(2 * time.Second)
	rc := r.send(Message{Key: "k", Body: "x"})
	if rc.Status != state.NotifyRateLimited || !strings.Contains(rc.Error, "per_key") || len(r.sink.Deliveries()) != 2 {
		t.Fatalf("per key: %+v", rc)
	}
	// another key still has its own allowance, until the global limit
	for i, key := range []string{"a", "b"} {
		r.now = r.now.Add(2 * time.Second)
		if rc := r.send(Message{Key: key, Body: "x"}); rc.Status != state.NotifyDelivered {
			t.Fatalf("key %d: %+v", i, rc)
		}
	}
	r.now = r.now.Add(2 * time.Second)
	if rc := r.send(Message{Key: "c", Body: "x"}); rc.Status != state.NotifyRateLimited || !strings.Contains(rc.Error, "global") {
		t.Fatalf("global: %+v", rc)
	}
	// critical is never rate limited
	r.now = r.now.Add(2 * time.Second)
	if rc := r.send(Message{Key: "k", Severity: "critical", Body: "now"}); rc.Status != state.NotifyDelivered {
		t.Errorf("critical bypasses: %+v", rc)
	}
	// the window ends
	r.now = r.now.Add(11 * time.Minute)
	if rc := r.send(Message{Key: "k", Body: "x"}); rc.Status != state.NotifyDelivered {
		t.Errorf("after the window: %+v", rc)
	}
}

func TestThePolicyDefaultsAreWhatTheBashAlertDid(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	if r.e.dedupeWindow() != time.Hour {
		t.Errorf("alert.sh sends one per kind per hour: %v", r.e.dedupeWindow())
	}
	// no rate limits unless the manifest sets them
	for i := 0; i < 20; i++ {
		r.now = r.now.Add(time.Second)
		if rc := r.send(Message{Body: "x"}); rc.Status != state.NotifyDelivered {
			t.Fatalf("%d: %+v", i, rc)
		}
	}
}

func TestTheSendTimeoutBoundsTheWholeSend(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // reading the body lets the server notice the client hanging up
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", slow.URL, slow.URL, slow.URL)}, nil)
	r.e.Adapters = nil
	r.e.Timeout = 150 * time.Millisecond
	start := time.Now()
	rc := r.send(Message{Body: "x"})
	if took := time.Since(start); took > 2*time.Second || rc.Status != state.NotifyQueued {
		t.Errorf("a send is bounded by the timeout, not by endpoints x 10 s: %v %+v", took, rc)
	}
}

func TestLegacyNtfyEnvBecomesTheFirstNotifier(t *testing.T) {
	var gotAuth, gotTitle, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotTitle, gotPath = r.Header.Get("Authorization"), r.Header.Get("Title"), r.URL.Path
	}))
	defer srv.Close()
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, "ntfy.env"), []byte("NTFY_URL="+srv.URL+"\nNTFY_TOPIC=rootiest-alerts\nNTFY_TOKEN=tk_legacy_token\n"), 0o600)
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {Tailnet: "100.64.0.1", Notify: &manifest.Notify{NtfyEnv: "ntfy.env"}}}}
	db, _ := state.Open(filepath.Join(t.TempDir(), "s.db"))
	defer db.Close()
	e, err := New(Config{Manifest: m, Self: "h1", Home: home, Store: db})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := e.Send(context.Background(), Message{Title: "t", Body: "b", Severity: "critical"})
	if err != nil || rc.Status != state.NotifyDelivered || gotAuth != "Bearer tk_legacy_token" || gotTitle != "t" || gotPath != "/rootiest-alerts" {
		t.Errorf("%+v %v auth=%q title=%q path=%q", rc, err, gotAuth, gotTitle, gotPath)
	}
	// declared notifiers win over the stopgap
	m.Notifiers = map[string]manifest.Notifier{"mine": ntfyN("")}
	e, _ = New(Config{Manifest: m, Self: "h1", Home: home})
	if len(e.notifiers) != 1 || e.notifiers["mine"].Kind == "" {
		t.Errorf("%v", e.notifiers)
	}
	// a broken env file is an error at New, never carrying a value
	os.WriteFile(filepath.Join(home, "ntfy.env"), []byte("NTFY_URL=nope\nNTFY_TOKEN=tk_legacy_token\n"), 0o600)
	m.Notifiers = nil
	if _, err := New(Config{Manifest: m, Self: "h1", Home: home}); err == nil || strings.Contains(err.Error(), "tk_legacy_token") {
		t.Errorf("%v", err)
	}
}

func TestNtfyRequestMatchesWhatTheBashAlertsSend(t *testing.T) {
	type req struct{ method, path, auth, title, prio, tags, body string }
	var got req
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = req{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Title"), r.Header.Get("Priority"), r.Header.Get("Tags"), string(b)}
	}))
	defer srv.Close()
	a := &NtfyAdapter{Topic: "rootiest-alerts"}
	// alert.sh: curl -H "Authorization: Bearer $token" -H "Title: $2" -H "Priority: high" -H "Tags: warning" -d "$3" $url/$topic
	if err := a.Send(context.Background(), srv.URL+"/", "tk_secret_value", Message{Severity: "warn", Title: "heracles: support snapshot failed", Body: "snapshot-rev.sh failed", Tags: []string{"warning"}}); err != nil {
		t.Fatal(err)
	}
	want := req{"POST", "/rootiest-alerts", "Bearer tk_secret_value", "heracles: support snapshot failed", "4", "warning", "snapshot-rev.sh failed"}
	if got != want { // ntfy takes the number 4 and the word high alike
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	for sev, prio := range map[string]string{"info": "2", "notice": "3", "warn": "4", "critical": "5"} {
		a.Send(context.Background(), srv.URL, "", Message{Severity: sev, Body: "x"})
		if got.prio != prio {
			t.Errorf("%s published at priority %s, want %s", sev, got.prio, prio)
		}
	}
	// a title with no body sends the title as the text
	a.Send(context.Background(), srv.URL, "", Message{Severity: "info", Title: "only a title"})
	if got.body != "only a title" {
		t.Errorf("body %q", got.body)
	}
}

func TestNtfyHeadersAreSafe(t *testing.T) {
	var title, tags string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		title, tags = r.Header.Get("Title"), r.Header.Get("Tags")
	}))
	defer srv.Close()
	a := &NtfyAdapter{Topic: "t"}
	if err := a.Send(context.Background(), srv.URL, "", Message{Severity: "info", Title: "two\nlines\r\nhere", Body: "x", Tags: []string{"ok", "bad tag", "x,y", "ünï", " spaced ", ""}}); err != nil {
		t.Fatal(err)
	}
	if title != "two lines here" || tags != "ok,spaced" {
		t.Errorf("title %q tags %q", title, tags)
	}
	// a title that is not ASCII is RFC 2047 encoded, which ntfy decodes, instead of being refused
	if err := a.Send(context.Background(), srv.URL, "", Message{Severity: "info", Title: "Déploiement ✓", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(title, "=?UTF-8?") {
		t.Errorf("title %q", title)
	}
}

func TestNtfyErrorsNeverCarryTheToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, "denied for Bearer "+r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("tok", srv.URL)}, nil)
	r.e.Adapters = nil
	rc := r.send(Message{Body: "x"})
	if rc.Status != state.NotifyQueued || strings.Contains(rc.Error, "tk_secret_value") {
		t.Errorf("the error is redacted: %+v", rc)
	}
	log, _ := r.db.Notifications(context.Background(), 1)
	if strings.Contains(log[0].LastError, "tk_secret_value") || len(log[0].Attempts) != 1 || strings.Contains(log[0].Attempts[0].Error, "tk_secret_value") {
		t.Errorf("nor is the log: %+v", log[0])
	}
}

func TestCheckSaysConfiguredUntilItHasSentSomething(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"good": ntfyN("tok", "http://g1", "http://g2"), "nosecret": ntfyN("absent", "http://n")}, nil)
	got := r.e.Check(context.Background(), false)
	status := map[string]string{}
	for _, c := range got {
		status[c.Notifier+" "+c.Endpoint] = c.Status
	}
	if status["good http://g1"] != "configured" || status["good http://g2"] != "configured" || status["nosecret "] != "fail" || len(r.sink.Deliveries()) != 0 {
		t.Errorf("without --send nothing leaves the host and nothing is called ok: %v", status)
	}
	r.sink.Fail("http://g2", errors.New("refused"))
	got = r.e.Check(context.Background(), true)
	status = map[string]string{}
	for _, c := range got {
		status[c.Notifier+" "+c.Endpoint] = c.Status
	}
	if status["good http://g1"] != "ok" || status["good http://g2"] != "fail" {
		t.Errorf("with --send: %v", status)
	}
	if d := r.sink.Deliveries(); len(d) != 1 || d[0].Message.Severity != "info" {
		t.Errorf("the probe is a quiet info message: %+v", d)
	}
	if log, _ := r.db.Notifications(context.Background(), 5); len(log) != 0 {
		t.Error("a check is not a notification: it is not logged and not deduped")
	}
}

func TestSecretsFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s.yaml")
	write := func(mode os.FileMode, s string) {
		os.Remove(p)
		if err := os.WriteFile(p, []byte(s), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, mode)
	}
	write(0o644, "notifiers: {tok: tk_secret_value}\n")
	if _, err := LoadSecrets(p); err == nil || !strings.Contains(err.Error(), "0600") || strings.Contains(err.Error(), "tk_secret_value") {
		t.Errorf("a file others can read is refused: %v", err)
	}
	write(0o600, "notifiers:\n  tok: tk_secret_value\n  hook: \"has#hash:and colon\"\n")
	s, err := LoadSecrets(p)
	if err != nil || s.Notifiers["tok"] != "tk_secret_value" || s.Notifiers["hook"] != "has#hash:and colon" {
		t.Fatalf("a hash and a colon in a value are the value: %+v %v", s, err)
	}
	write(0o600, "")
	if s, err := LoadSecrets(p); err != nil || len(s.Notifiers) != 0 {
		t.Errorf("an empty file has no secrets: %+v %v", s, err)
	}
	write(0o600, "notifiers: {tok: abc}\n")
	if _, err := LoadSecrets(p); err == nil || !strings.Contains(err.Error(), "shorter") {
		t.Errorf("a short secret: %v", err)
	}
	write(0o600, "notifiers: {tok: tk_secret_value}\nextra: tk_secret_value\n")
	if _, err := LoadSecrets(p); err == nil || strings.Contains(err.Error(), "tk_secret_value") {
		t.Errorf("unknown keys are refused without echoing: %v", err)
	}
	write(0o600, "notifiers: [tk_secret_value]\n")
	if _, err := LoadSecrets(p); err == nil || strings.Contains(err.Error(), "tk_secret_value") {
		t.Errorf("a wrong type: %v", err)
	}
	if _, err := LoadSecrets(filepath.Join(dir, "absent.yaml")); err == nil {
		t.Error("a missing file is an error")
	}
	// redaction
	s = &Secrets{Notifiers: map[string]string{"a": "tk_secret_value", "b": "hook_value_123"}}
	if got := s.Redact("POST /hooks/hook_value_123 Bearer tk_secret_value"); strings.Contains(got, "hook_value") || strings.Contains(got, "tk_secret") {
		t.Errorf("%q", got)
	}
	var none *Secrets
	if none.Redact("x") != "x" {
		t.Error("nil secrets redact nothing")
	}
}

func TestAPerKeyLimitDoesNotCountMessagesWithoutAKey(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, &manifest.Notifications{Rate: &manifest.NotifyRate{PerKey: "1/10m"}})
	for i := 0; i < 3; i++ {
		r.now = r.now.Add(time.Second)
		if rc := r.send(Message{Body: "no key"}); rc.Status != state.NotifyDelivered {
			t.Fatalf("message %d without a key is not limited by a per-key rule: %+v", i, rc)
		}
	}
}

func TestANotifierWithNoEndpointsSaysSo(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": {Kind: manifest.NotifierNtfy, Topic: "t"}}, nil)
	if rc := r.send(Message{Body: "x"}); rc.Status != state.NotifyQueued || !strings.Contains(rc.Error, "n: no endpoints") {
		t.Errorf("%+v", rc)
	}
}

type cancelAdapter struct {
	cancel context.CancelFunc
	calls  *int
}

func (a cancelAdapter) Send(ctx context.Context, _, _ string, _ Message) error {
	*a.calls++
	a.cancel()
	return errors.New("refused")
}

func TestNoEndpointIsTriedOnceTheSendHasRunOutOfTime(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://a", "http://b", "http://c")}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	r.e.Adapters["n"] = cancelAdapter{cancel: cancel, calls: &calls}
	rc, err := r.e.Send(ctx, Message{Body: "x"})
	if err != nil || rc.Status != state.NotifyQueued || calls != 1 || len(rc.Attempts) != 1 {
		t.Errorf("a cancelled send stops at once and is still logged: calls %d %+v %v", calls, rc, err)
	}
	if log, _ := r.db.Notifications(context.Background(), 1); len(log) != 1 || log[0].Status != state.NotifyQueued {
		t.Errorf("%+v", log)
	}
}

// writeSecret writes a secrets file the way a person would: readable by its owner only.
func writeSecret(path, body string) error {
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// A fallback group is one step of a route: its notifiers are tried in order until one takes the message, and under "all" the route goes on to the next
// step whichever of the group took it.
func TestFallbackGroupsInARoute(t *testing.T) {
	notifiers := map[string]manifest.Notifier{"mail": ntfyN("", "http://mail"), "resend": ntfyN("", "http://resend"), "chat": ntfyN("", "http://chat")}
	policy := &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{
		"digest": {Notifiers: []manifest.NotifyStep{{"mail", "resend"}, {"chat"}}, Deliver: manifest.DeliverAll}}}
	sent := func(r *rig) []string {
		var out []string
		for _, d := range r.sink.Deliveries() {
			out = append(out, d.Notifier)
		}
		return out
	}
	// the first of the group takes it: the second of the group is not tried, the next step is
	r := newRig(t, notifiers, policy)
	rc := r.send(Message{Route: "digest", Body: "x"})
	if got := sent(r); rc.Status != state.NotifyDelivered || strings.Join(got, ",") != "mail,chat" || rc.Error != "" {
		t.Fatalf("group head takes it: %v %+v", got, rc)
	}
	// the first of the group is down: the second takes it, and the next step still gets it
	r = newRig(t, notifiers, policy)
	r.sink.Fail("http://mail", errors.New("down"))
	rc = r.send(Message{Route: "digest", Body: "x"})
	if got := sent(r); rc.Status != state.NotifyDelivered || strings.Join(got, ",") != "resend,chat" || !strings.Contains(rc.Error, "mail: down") {
		t.Fatalf("group falls back: %v %+v", got, rc)
	}
	// the whole group is down: the other step still delivers it, and the error names both
	r = newRig(t, notifiers, policy)
	r.sink.Fail("http://mail", errors.New("down"))
	r.sink.Fail("http://resend", errors.New("refused"))
	rc = r.send(Message{Route: "digest", Body: "x"})
	if got := sent(r); rc.Status != state.NotifyDelivered || strings.Join(got, ",") != "chat" || !strings.Contains(rc.Error, "resend: refused") {
		t.Fatalf("group down: %v %+v", got, rc)
	}
	// under "first" a group that takes it ends the route
	first := &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"digest": {Notifiers: []manifest.NotifyStep{{"mail", "resend"}, {"chat"}}}}}
	r = newRig(t, notifiers, first)
	r.sink.Fail("http://mail", errors.New("down"))
	rc = r.send(Message{Route: "digest", Body: "x"})
	if got := sent(r); rc.Status != state.NotifyDelivered || strings.Join(got, ",") != "resend" || rc.Error != "" {
		t.Fatalf("first, group falls back: %v %+v", got, rc)
	}
}

func TestALinkItsLabelAndTheEndAreChecked(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	good := Message{Body: "x", Link: "https://hermes.example.org/r/abc?a=1", LinkLabel: strings.Repeat("é", 60), Until: t0.Add(90 * 24 * time.Hour)}
	if rc := r.send(good); rc.Status != state.NotifyDelivered {
		t.Fatalf("%+v", rc)
	}
	long := "https://hermes.example.org/"
	for name, change := range map[string]func(*Message){
		"http":                 func(m *Message) { m.Link = "http://hermes.example.org/" },
		"another scheme":       func(m *Message) { m.Link = "javascript:alert(1)" },
		"a scheme in capitals": func(m *Message) { m.Link = "HTTPS://hermes.example.org/" }, // an email would leave out its button, and a page refuses it
		"no scheme":            func(m *Message) { m.Link = "hermes.example.org/r/1" },
		"no host":              func(m *Message) { m.Link = "https:///r/1" },
		"a password in it":     func(m *Message) { m.Link = "https://a:b@hermes.example.org/" },
		"a user in it":         func(m *Message) { m.Link = "https://a@hermes.example.org/" },
		"two lines":            func(m *Message) { m.Link = "https://hermes.example.org/\nX: y" },
		"a space":              func(m *Message) { m.Link = "https://hermes.example.org/a b" },
		"not ascii":            func(m *Message) { m.Link = "https://hermes.example.org/é" },
		"too long":             func(m *Message) { m.Link = long + strings.Repeat("a", 501-len(long)) },
		"a label too long":     func(m *Message) { m.LinkLabel = strings.Repeat("a", 61) },
		"a label on two lines": func(m *Message) { m.LinkLabel = "Open\nit" },
		"an end too far off":   func(m *Message) { m.Until = t0.Add(90*24*time.Hour + time.Second) },
		"an end in the past":   func(m *Message) { m.Until = t0 },
	} {
		m := good
		change(&m)
		if _, err := r.e.Send(context.Background(), m); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	good.Link = long + strings.Repeat("a", 500-len(long))
	if rc := r.send(good); rc.Status != state.NotifyDelivered {
		t.Errorf("500 bytes: %+v", rc)
	}
}
