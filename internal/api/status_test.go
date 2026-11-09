// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type fakeStatusCommand struct{ ran []string }

func (f *fakeStatusCommand) CheckToken(tok string) bool { return tok == "slash-token" }
func (f *fakeStatusCommand) Run(_ context.Context, line, by string) string {
	f.ran = append(f.ran, line+" by "+by)
	return "ran it"
}

const statusUser = "798yooud8bgx5mpfj7nkuhpgqo"

func statusServer(t *testing.T, who caller) (*Server, *fakeStatusCommand) {
	s := newServer(t, who, false)
	s.Manifest.Notifiers = map[string]manifest.Notifier{"mm": {Kind: manifest.NotifierMattermost, Server: "beta", Users: map[string]string{statusUser: "rootiest"}}}
	f := &fakeStatusCommand{}
	s.StatusCommand = f
	return s, f
}

func statusPost(s *Server, token, user string) *httptest.ResponseRecorder {
	form := url.Values{"token": {token}, "user_id": {user}, "text": {"post --to public hello"}}
	req := httptest.NewRequest(http.MethodPost, "/v1/status/mattermost", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return do(s, req)
}

func TestStatusCommandForAListedUser(t *testing.T) {
	s, f := statusServer(t, host("beta"))
	rec := statusPost(s, "slash-token", statusUser)
	var got map[string]string
	json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got["response_type"] != "ephemeral" || got["text"] != "ran it" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(f.ran) != 1 || f.ran[0] != "post --to public hello by rootiest" {
		t.Errorf("%v", f.ran)
	}
}

func TestStatusCommandRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		who         caller
		token, user string
		code        int
	}{
		"a device":                  {device("phone"), "slash-token", statusUser, http.StatusForbidden},
		"another host":              {host("alpha"), "slash-token", statusUser, http.StatusOK},
		"unknown caller":            {caller{}, "slash-token", statusUser, http.StatusForbidden},
		"wrong token":               {host("beta"), "nope", statusUser, http.StatusForbidden},
		"no token":                  {host("beta"), "", statusUser, http.StatusForbidden},
		"a user the manifest lacks": {host("beta"), "slash-token", "someoneelse0000000000000000", http.StatusOK},
	} {
		s, f := statusServer(t, c.who)
		rec := statusPost(s, c.token, c.user)
		if rec.Code != c.code || len(f.ran) != 0 {
			t.Errorf("%s: %d, ran %v: %s", name, rec.Code, f.ran, rec.Body)
		}
		if c.code == http.StatusOK && !strings.Contains(rec.Body.String(), "not allowed") {
			t.Errorf("%s: %s", name, rec.Body)
		}
	}
	off := newServer(t, host("beta"), false)
	if rec := statusPost(off, "slash-token", statusUser); rec.Code != http.StatusForbidden {
		t.Errorf("a host without the command: %d", rec.Code)
	}
}

func statusNotifyServer(t *testing.T, who caller) (*Server, *fakeNotifier) {
	s := newServer(t, who, false)
	f := &fakeNotifier{rc: notify.Receipt{Status: state.NotifyDelivered, Route: "warn"}}
	s.Notify = f
	s.StatusToken = func(tok string) bool { return tok == "page-token" }
	return s, f
}

func statusNotifyPost(s *Server, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/status/notify", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	return do(s, req)
}

func TestStatusNotifyFromADeviceWithTheToken(t *testing.T) {
	s, f := statusNotifyServer(t, device("phone"))
	rec := statusNotifyPost(s, "page-token", `{"source":"heracles","severity":"warn","title":"T","body":"B"}`)
	var rc notify.Receipt
	json.Unmarshal(rec.Body.Bytes(), &rc)
	if rec.Code != http.StatusOK || rc.Status != state.NotifyDelivered || len(f.got) != 1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if m := f.got[0]; m.Source != "phone/status" || m.Severity != "warn" || m.Title != "T" || m.Body != "B" {
		t.Errorf("the source is the caller's, whatever it claims: %+v", m)
	}
}

func TestStatusNotifyTakesOnlyTheText(t *testing.T) {
	s, f := statusNotifyServer(t, device("phone"))
	statusNotifyPost(s, "page-token", `{"title":"T","body":"B","route":"failover-status","key":"k","relay":true,"id":"abcdefgh12","event":"failover.status","no_dedupe":true,"actions":[{"label":"x"}]}`)
	if len(f.got) != 1 {
		t.Fatalf("%+v", f.got)
	}
	if m := f.got[0]; m.Route != "" || m.Key != "" || m.Relay || m.ID != "" || m.Event != "" || m.NoDedupe || len(m.Actions) != 0 {
		t.Errorf("%+v", m)
	}
}

func TestStatusNotifyRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		who   caller
		token string
		off   bool
	}{
		"a host":          {host("beta"), "page-token", false},
		"a stranger":      {caller{}, "page-token", false},
		"the wrong token": {device("phone"), "nope", false},
		"no token set":    {device("phone"), "page-token", true},
	} {
		s, f := statusNotifyServer(t, tc.who)
		if tc.off {
			s.StatusToken = nil
		}
		if rec := statusNotifyPost(s, tc.token, `{"body":"B"}`); rec.Code != http.StatusForbidden || len(f.got) != 0 {
			t.Errorf("%s: %d %+v", name, rec.Code, f.got)
		}
	}
	s, f := statusNotifyServer(t, device("phone"))
	if rec := statusNotifyPost(s, "page-token", `{"body":"B","nonsense":1}`); rec.Code != http.StatusBadRequest || len(f.got) != 0 {
		t.Errorf("an unknown field: %d", rec.Code)
	}
	s.Notify = nil
	if rec := statusNotifyPost(s, "page-token", `{"body":"B"}`); rec.Code != http.StatusForbidden {
		t.Errorf("no notifiers: %d", rec.Code)
	}
}
