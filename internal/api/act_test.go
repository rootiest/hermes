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

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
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

const mmUser = "abcdefghijklmnopqrstuvwxyz"

func mattermostServer(t *testing.T, who caller) (*Server, *fakeActor) {
	s, a := actServer(t, who)
	s.Manifest.Notifiers = map[string]manifest.Notifier{"mm": {Kind: manifest.NotifierMattermost, Endpoints: []string{"https://c"}, Secret: "h",
		Server: "alpha", Users: map[string]string{mmUser: "rootiest"}}}
	return s, a
}

func ephemeral(rec *httptest.ResponseRecorder) string {
	var got map[string]any
	json.Unmarshal(rec.Body.Bytes(), &got)
	s, _ := got["ephemeral_text"].(string)
	return s
}

func mmPress(user, token string) *http.Request {
	b, _ := json.Marshal(map[string]any{"user_id": user, "user_name": "someone", "post_id": "p1",
		"context": map[string]string{"token": token, "title": "Atlas down", "text": "allow?", "color": "#dc2626", "footer": "beta/failover · critical"}})
	return httptest.NewRequest(http.MethodPost, "/v1/act/mattermost", strings.NewReader(string(b)))
}

func TestAMattermostButtonIsPressedFromItsServerByAListedUser(t *testing.T) {
	s, a := mattermostServer(t, host("alpha"))
	rec := do(s, mmPress(mmUser, "T1"))
	var got struct {
		Update struct {
			Message *string `json:"message"`
			Props   struct {
				Attachments []map[string]any `json:"attachments"`
			} `json:"props"`
		} `json:"update"`
		Ephemeral string `json:"ephemeral_text"`
	}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || len(a.acted) != 1 || a.acted[0] != "T1 by rootiest" {
		t.Fatalf("%d %s %v", rec.Code, rec.Body, a.acted)
	}
	att := got.Update.Props.Attachments
	if len(att) != 1 || att[0]["title"] != "Atlas down" || att[0]["color"] != "#dc2626" || att[0]["footer"] != "beta/failover · critical" || att[0]["actions"] != nil {
		t.Fatalf("the post is replaced, without its buttons: %+v", att)
	}
	if txt, _ := att[0]["text"].(string); !strings.HasPrefix(txt, "allow?\n\n**Allow recorded** by rootiest at ") || !strings.HasSuffix(txt, " UTC") {
		t.Errorf("it says what was done and who answered, under the request: %q", txt)
	}
	if got.Ephemeral != "Allow recorded" {
		t.Errorf("%q", got.Ephemeral)
	}
}

func TestAMattermostPressFromAnywhereElseOrAnyoneElseIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		who  caller
		user string
		code int
	}{
		"a device":          {device("phone"), mmUser, http.StatusForbidden},
		"another host":      {host("beta"), mmUser, http.StatusOK},
		"an unlisted user":  {host("alpha"), "zyxwvutsrqponmlkjihgfedcba", http.StatusOK},
		"no user":           {host("alpha"), "", http.StatusOK},
		"an unknown caller": {caller{}, mmUser, http.StatusForbidden},
	} {
		s, a := mattermostServer(t, c.who)
		rec := do(s, mmPress(c.user, "T1"))
		if rec.Code != c.code || len(a.acted) != 0 {
			t.Errorf("%s: %d %s %v", name, rec.Code, rec.Body, a.acted)
		}
		if c.code == http.StatusOK && ephemeral(rec) != "You are not allowed to answer this." {
			t.Errorf("%s: Mattermost tells only who pressed: %s", name, rec.Body)
		}
	}
	s, a := mattermostServer(t, host("alpha"))
	a.err = notify.ErrReplayToken
	rec := do(s, mmPress(mmUser, "T1"))
	if rec.Code != http.StatusOK || !strings.HasPrefix(ephemeral(rec), "Not done: ") || strings.Contains(rec.Body.String(), "update") {
		t.Errorf("a refused token is said to who pressed, and the post stays: %s", rec.Body)
	}
	if rec := do(s, httptest.NewRequest(http.MethodPost, "/v1/act/mattermost", strings.NewReader("{not json"))); rec.Code != http.StatusBadRequest {
		t.Errorf("%d", rec.Code)
	}
	s.Act = nil
	if rec := do(s, mmPress(mmUser, "T1")); rec.Code != http.StatusForbidden {
		t.Errorf("no actor, no buttons: %d", rec.Code)
	}
}
