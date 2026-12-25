// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package statuspage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestOwnsNotice(t *testing.T) {
	id := NoticeID("atlas")
	if !strings.HasPrefix(id, "atlas-") || !OwnsNotice("atlas", id) || !regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`).MatchString(id) {
		t.Fatalf("%q", id)
	}
	for _, other := range []string{"atlas", "atlas-", "atla-123456", "atlasx-123456", "heracles-123456", "x-atlas-123456", "atlas-12/34"} {
		if OwnsNotice("atlas", other) {
			t.Errorf("%q is atlas's", other)
		}
	}
}

func TestCheckRelayed(t *testing.T) {
	m := message("atlas-0123456789ab")
	m.Until = t0.Add(time.Hour)
	if err := CheckRelayed("atlas", m, t0); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*Message){
		"not its id":   func(m *Message) { m.ID = "heracles-0123456789ab" },
		"no until":     func(m *Message) { m.Until = time.Time{} },
		"until passed": func(m *Message) { m.Until = t0 },
		"too far":      func(m *Message) { m.Until = t0.Add(MaxRelayUntil + time.Second) },
		"a title":      func(m *Message) { m.Title = "Sign in again" },
		"a link":       func(m *Message) { m.Link = "https://hermes.example.org/r/1" },
	} {
		bad := m
		mod(&bad)
		if err := CheckRelayed("atlas", bad, t0); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestClientNotices(t *testing.T) {
	c, a, b := rig(t)
	ctx := context.Background()
	m := message("atlas-0123456789ab")
	m.Wake = true
	if r := c.PostNotice(ctx, m); !r.OK || !r.Some || a.woken+b.woken != 0 {
		t.Fatalf("%+v, woken %d", r, a.woken+b.woken)
	}
	b.down = true
	if r := c.PostNotice(ctx, message("atlas-other000001")); r.OK || !r.Some {
		t.Errorf("on one page of two: %+v", r)
	}
	if r := c.WithdrawNotice(ctx, m.ID); r.OK || !strings.Contains(r.Text, "Missed by atlas") {
		t.Errorf("a page that did not answer still shows it: %+v", r)
	}
	b.down = false
	if r := c.WithdrawNotice(ctx, "atlas-nowhere00001"); !r.OK {
		t.Errorf("a notice on no page is withdrawn: %+v", r)
	}
	a.down, b.down = true, true
	if r := c.PostNotice(ctx, message("atlas-third0000001")); r.OK || r.Some {
		t.Errorf("on no page: %+v", r)
	}
}

// fakeRelayHost is a Hermes running the page: it answers POST /v1/status/relay, or fails.
type fakeRelayHost struct {
	srv    *httptest.Server
	status int
	got    []RelayRequest
	signed []string
}

func newRelayHost(t *testing.T, status int) *fakeRelayHost {
	f := &fakeRelayHost{status: status}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != RelayPath {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var rq RelayRequest
		json.Unmarshal(b, &rq)
		f.got = append(f.got, rq)
		f.signed = append(f.signed, r.Header.Get("X-Test-Signed-For"))
		if f.status != http.StatusOK {
			w.WriteHeader(f.status)
			json.NewEncoder(w).Encode(map[string]string{"error": "not allowed"})
			return
		}
		json.NewEncoder(w).Encode(NoticeResult{Text: "Posted it.", OK: true, Some: true})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestRelayAsksTheNextHostOnlyWhenOneDidNotTakeIt(t *testing.T) {
	down, up, after := newRelayHost(t, http.StatusServiceUnavailable), newRelayHost(t, http.StatusOK), newRelayHost(t, http.StatusOK)
	r := &Relay{
		Hosts: []Page{{Host: "heracles", URL: down.srv.URL}, {Host: "atlas", URL: up.srv.URL}, {Host: "hestia", URL: after.srv.URL}},
		Sign: func(req *http.Request, _ []byte, target string) error {
			req.Header.Set("X-Test-Signed-For", target)
			return nil
		},
	}
	m := message("iolaus-0123456789ab")
	m.Wake = true
	res := r.PostNotice(context.Background(), m)
	if !res.OK || res.Text != "Posted it. (through atlas)" {
		t.Fatalf("%+v", res)
	}
	if len(down.got) != 1 || len(up.got) != 1 || len(after.got) != 0 {
		t.Fatalf("asked %d, %d, %d", len(down.got), len(up.got), len(after.got))
	}
	if up.got[0].Post == nil || up.got[0].Post.ID != m.ID || up.got[0].Post.Wake {
		t.Errorf("the request: %+v", up.got[0].Post)
	}
	if down.signed[0] != "heracles" || up.signed[0] != "atlas" {
		t.Errorf("each request is signed for the host it goes to: %v %v", down.signed, up.signed)
	}
	if res := r.WithdrawNotice(context.Background(), m.ID); !res.OK || up.got[1].Withdraw != m.ID {
		t.Errorf("withdraw: %+v %+v", res, up.got)
	}

	up.status, after.status = http.StatusForbidden, http.StatusForbidden
	res = r.PostNotice(context.Background(), m)
	if res.OK || res.Some || !strings.Contains(res.Text, "atlas: not allowed (403)") {
		t.Errorf("nobody took it: %+v", res)
	}
	if res := (&Relay{}).PostNotice(context.Background(), m); res.Some || !strings.Contains(res.Text, "No host runs") {
		t.Errorf("no hosts: %+v", res)
	}
}
