// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

type fakeActor struct {
	err     error
	checked []string
	acted   []string
}

func (f *fakeActor) Check(_ *http.Request, tok string) (notify.ActionToken, error) {
	f.checked = append(f.checked, tok)
	return notify.ActionToken{Op: "failover.answer", Target: "beta", Expires: 1_700_000_000}, f.err
}

func (f *fakeActor) Act(_ *http.Request, tok, by string) (string, error) {
	f.acted = append(f.acted, tok+" by "+by)
	if f.err != nil {
		return "", f.err
	}
	return "Allow recorded", nil
}

func actServer(t *testing.T, who caller) (*Server, *fakeActor) {
	s := newServer(t, who, false)
	a := &fakeActor{}
	s.Act = a
	return s, a
}

func do(s *Server, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAButtonIsPressedByADeviceOnly(t *testing.T) {
	s, a := actServer(t, device("phone"))
	rec := do(s, httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader(`{"token":"T1"}`)))
	var got map[string]string
	json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got["done"] != "Allow recorded" || len(a.acted) != 1 || a.acted[0] != "T1 by phone" {
		t.Fatalf("the ntfy button (JSON): %d %s %v", rec.Code, rec.Body, a.acted)
	}
	for name, who := range map[string]caller{"a host": host("alpha")} {
		s, a := actServer(t, who)
		if rec := do(s, httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader(`{"token":"T1"}`))); rec.Code != http.StatusForbidden || len(a.acted) != 0 {
			t.Errorf("%s: %d", name, rec.Code)
		}
		if rec := do(s, httptest.NewRequest(http.MethodGet, "/v1/act/confirm?token=T1", nil)); rec.Code != http.StatusForbidden || len(a.checked) != 0 {
			t.Errorf("%s, the page: %d", name, rec.Code)
		}
	}
	none := newServer(t, device("phone"), false)
	if rec := do(none, httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader(`{"token":"T1"}`))); rec.Code != http.StatusForbidden {
		t.Errorf("a host with no buttons: %d", rec.Code)
	}
	unknown := newServer(t, caller{}, false) // an empty identity is unknown
	unknown.Act = &fakeActor{}
	if rec := do(unknown, httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader(`{"token":"T1"}`))); rec.Code != http.StatusForbidden {
		t.Errorf("an unknown caller: %d", rec.Code)
	}
}

func TestTheConfirmPageAsksWithoutUsingTheToken(t *testing.T) {
	s, a := actServer(t, device("phone"))
	rec := do(s, httptest.NewRequest(http.MethodGet, "/v1/act/confirm?token=T2", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<form method="post" action="/v1/act">`) || !strings.Contains(rec.Body.String(), `value="T2"`) ||
		len(a.checked) != 1 || len(a.acted) != 0 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("%d %s %v %v", rec.Code, rec.Body, a.checked, a.acted)
	}
	a.err = notify.ErrExpiredToken
	if rec := do(s, httptest.NewRequest(http.MethodGet, "/v1/act/confirm?token=T2", nil)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "cannot be pressed: expired") {
		t.Errorf("expired: %d %s", rec.Code, rec.Body)
	}
	// the page's form posts the token and gets a page back
	a.err = nil
	req := httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader(url.Values{"token": {"T2"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = do(s, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<h2>Done</h2><p>Allow recorded</p>") || a.acted[0] != "T2 by phone" {
		t.Errorf("the form: %d %s %v", rec.Code, rec.Body, a.acted)
	}
	a.err = notify.ErrReplayToken
	req = httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader("token=T2"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if rec := do(s, req); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "<h2>Not done</h2>") {
		t.Errorf("pressed twice, the form: %d %s", rec.Code, rec.Body)
	}
}

func TestARefusedPressSaysWhy(t *testing.T) {
	for err, code := range map[error]int{
		notify.ErrReplayToken:                     http.StatusConflict,
		notify.ErrWrongTarget:                     http.StatusMisdirectedRequest,
		notify.ErrInvalidToken:                    http.StatusBadRequest,
		notify.ErrExpiredToken:                    http.StatusBadRequest,
		errors.New("group b is decided by atlas"): http.StatusUnprocessableEntity,
	} {
		s, a := actServer(t, device("phone"))
		a.err = err
		rec := do(s, httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader(`{"token":"T3"}`)))
		if rec.Code != code || !strings.Contains(rec.Body.String(), err.Error()) {
			t.Errorf("%v: %d %s", err, rec.Code, rec.Body)
		}
	}
	s, a := actServer(t, device("phone"))
	for _, body := range []string{`{}`, `nope`, `{"token":""}`} {
		if rec := do(s, httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader(body))); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, rec.Code)
		}
	}
	if len(a.acted) != 0 {
		t.Error("nothing without a token reaches the actor")
	}
}
