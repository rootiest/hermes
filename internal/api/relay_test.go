// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
)

type fakeRelay struct {
	posted    []statuspage.Message
	withdrawn []string
	err       error
}

func (f *fakeRelay) Noticer() (statuspage.Noticer, error) { return f, f.err }

func (f *fakeRelay) PostNotice(_ context.Context, m statuspage.Message) statuspage.NoticeResult {
	f.posted = append(f.posted, m)
	return statuspage.NoticeResult{Text: "Posted " + m.ID, OK: true, Some: true}
}

func (f *fakeRelay) WithdrawNotice(_ context.Context, id string) statuspage.NoticeResult {
	f.withdrawn = append(f.withdrawn, id)
	return statuspage.NoticeResult{Text: "Withdrew " + id, OK: true, Some: true}
}

// relayServer is beta, running the page, with alpha's key listed; alpha calls it.
func relayServer(t *testing.T) (*Server, *fakeRelay, func(body string) *httptest.ResponseRecorder) {
	k, pub := keyFor(t)
	s, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	f := &fakeRelay{}
	s.StatusRelay = f
	send := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, statuspage.RelayPath, strings.NewReader(body))
		k.SignRequest(req, []byte(body), "alpha", "beta", time.Now())
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	return s, f, send
}

func relayPost(id string, until time.Time) string {
	m := statuspage.Message{ID: id, At: time.Now().UTC().Truncate(time.Second), To: []string{"public"}, Severity: "notice", Text: "Rebooting", By: "someone-else", Wake: true,
		Until: until}
	b, _ := json.Marshal(statuspage.RelayRequest{Post: &m})
	return string(b)
}

func TestStatusRelayPostsAHostsOwnNotice(t *testing.T) {
	_, f, send := relayServer(t)
	rec := send(relayPost("alpha-0123456789ab", time.Now().Add(time.Hour)))
	var ans statuspage.NoticeResult
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &ans) != nil || !ans.OK || ans.Text != "Posted alpha-0123456789ab" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(f.posted) != 1 || f.posted[0].By != "alpha" || f.posted[0].Wake {
		t.Errorf("by is pinned to the caller and nothing wakes the apps: %+v", f.posted)
	}
	if rec := send(`{"withdraw":"alpha-0123456789ab"}`); rec.Code != http.StatusOK || len(f.withdrawn) != 1 {
		t.Errorf("withdraw: %d %s", rec.Code, rec.Body)
	}
}

func TestStatusRelayRefuses(t *testing.T) {
	_, f, send := relayServer(t)
	now := time.Now()
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"another host's id":         {relayPost("beta-0123456789ab", now.Add(time.Hour)), http.StatusForbidden},
		"an id with no host":        {relayPost("0123456789abcdef", now.Add(time.Hour)), http.StatusForbidden},
		"a prefix of the name":      {relayPost("alphabet-012345", now.Add(time.Hour)), http.StatusForbidden},
		"no until":                  {relayPost("alpha-0123456789ab", time.Time{}), http.StatusForbidden},
		"an until that has passed":  {relayPost("alpha-0123456789ab", now.Add(-time.Minute)), http.StatusForbidden},
		"an until over a week away": {relayPost("alpha-0123456789ab", now.Add(statuspage.MaxRelayUntil+time.Hour)), http.StatusForbidden},
		"withdrawing another's":     {`{"withdraw":"beta-0123456789ab"}`, http.StatusForbidden},
		"neither":                   {`{}`, http.StatusBadRequest},
		"both":                      {`{"withdraw":"alpha-1","post":{"id":"alpha-0123456789ab"}}`, http.StatusBadRequest},
		"an unknown field":          {`{"withdraw":"alpha-1","wake":true}`, http.StatusBadRequest},
	} {
		if rec := send(c.body); rec.Code != c.want {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(f.posted)+len(f.withdrawn) != 0 {
		t.Errorf("a refused request reached the pages: %+v %+v", f.posted, f.withdrawn)
	}
}

func TestStatusRelayNeedsASignedHostAndAPageHost(t *testing.T) {
	s, f, send := relayServer(t)
	body := relayPost("alpha-0123456789ab", time.Now().Add(time.Hour))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, statuspage.RelayPath, strings.NewReader(body)))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unsigned: %d", rec.Code)
	}
	s.Auth = device("phone")
	if rec := send(body); rec.Code != http.StatusForbidden {
		t.Errorf("a device: %d", rec.Code)
	}
	s.Auth = host("alpha")
	f.err = errors.New("no token")
	if rec := send(body); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no token here: %d %s", rec.Code, rec.Body)
	}
	s.StatusRelay = nil
	if rec := send(body); rec.Code != http.StatusForbidden {
		t.Errorf("not a page host: %d", rec.Code)
	}
	if len(f.posted) != 0 {
		t.Errorf("%+v", f.posted)
	}
}
