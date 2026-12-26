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
)

type fakeSyncer struct {
	asked   []string
	updated []*SyncImage
	reqs    []SyncRequest
	err     error
}

func (f *fakeSyncer) SyncStandby(_ context.Context, caller string, req SyncRequest) (json.RawMessage, error) {
	group := req.Group
	f.asked = append(f.asked, group+" "+caller)
	f.updated = append(f.updated, req.Updated)
	f.reqs = append(f.reqs, req)
	if caller != "alpha" {
		return nil, ErrNotAllowed
	}
	if f.err != nil {
		return nil, f.err
	}
	return json.RawMessage(`{"group":"` + group + `","items":[]}`), nil
}

func TestTheSyncRequestIsSignedByTheHome(t *testing.T) {
	k, pub := keyFor(t)
	s, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	f := &fakeSyncer{}
	s.Sync = f
	post := func(s *Server, body string, signed bool) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/update/sync", strings.NewReader(body))
		if signed {
			k.SignRequest(req, []byte(body), "alpha", "beta", time.Now())
		}
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post(s, `{"group":"a"}`, true); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"group":"a"`) || len(f.asked) != 1 || f.asked[0] != "a alpha" {
		t.Fatalf("a signed sync answers with what it did: %d %s %v", rec.Code, rec.Body, f.asked)
	}
	if rec := post(s, `{"group":"a"}`, false); rec.Code == http.StatusOK || len(f.asked) != 1 {
		t.Errorf("unsigned: %d", rec.Code)
	}
	for _, b := range []string{`{}`, `{"group":"a","x":1}`, `not json`} {
		if rec := post(s, b, true); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", b, rec.Code)
		}
	}
	if f.updated[0] != nil {
		t.Errorf("a request without the updated image passes none: %+v", f.updated[0])
	}
	if rec := post(s, `{"group":"a","updated":{"service":"memos","ref":"neosmemo/memos:26.11.0","id":"sha256:new","digests":["neosmemo/memos@sha256:087e"]}}`, true); rec.Code != http.StatusOK || len(f.updated) != 2 ||
		f.updated[1] == nil || f.updated[1].ID != "sha256:new" || f.updated[1].Ref != "neosmemo/memos:26.11.0" || len(f.updated[1].Digests) != 1 {
		t.Fatalf("the updated image reaches the syncer: %d %s %+v", rec.Code, rec.Body, f.updated)
	}
	for _, b := range []string{`{"group":"a","updated":{"service":"memos","ref":"m:1"}}`, `{"group":"a","updated":{"ref":"m:1","id":"sha256:x"}}`,
		`{"group":"a","updated":{"service":"memos","ref":"m:1","id":"sha256:x","x":1}}`} {
		if rec := post(s, b, true); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", b, rec.Code)
		}
	}
	// a moved compose tag, and the check before it, reach the syncer; a move without its parts, or a check without a move, does not
	mv := `"move":{"service":"memos","compose":"memos","from":"neosmemo/memos:26.11.0","to":"neosmemo/memos:26.11.2@sha256:ab"}`
	if rec := post(s, `{"group":"a","check":true,`+mv+`}`, true); rec.Code != http.StatusOK {
		t.Fatalf("check: %d %s", rec.Code, rec.Body)
	}
	if r := f.reqs[len(f.reqs)-1]; !r.Check || r.Move == nil || r.Move.To != "neosmemo/memos:26.11.2@sha256:ab" || r.Move.Compose != "memos" {
		t.Errorf("the move reaches the syncer: %+v", r)
	}
	for _, b := range []string{`{"group":"a","check":true}`, `{"group":"a","move":{"service":"memos","compose":"memos","from":"m:1"}}`,
		`{"group":"a","move":{"service":"memos","from":"m:1","to":"m:2"}}`} {
		if rec := post(s, b, true); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", b, rec.Code)
		}
	}
	f.err = errors.New("group a is not idle: plan p1 is running")
	if rec := post(s, `{"group":"a"}`, true); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not idle") {
		t.Errorf("a sync that must not run now says why: %d %s", rec.Code, rec.Body)
	}
	s2, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	if rec := post(s2, `{"group":"a"}`, true); rec.Code != http.StatusForbidden {
		t.Errorf("a host that is no group's backup: %d", rec.Code)
	}
}

func TestABackupReadsTheMovesItMissed(t *testing.T) {
	s, _ := signedServer(t, nil)
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/update/moves/a", nil))
		return rec
	}
	if rec := get(); rec.Code != http.StatusNotFound {
		t.Errorf("no group's home: %d", rec.Code)
	}
	var err error
	s.Moves = func(_ context.Context, caller, group string) ([]SyncMove, error) {
		if caller != "alpha" || group != "a" {
			t.Errorf("%s %s", caller, group)
		}
		return []SyncMove{{Service: "gitea", Compose: "gitea", From: "gitea/gitea:28.3.0", To: "gitea/gitea:28.3.2"}}, err
	}
	var a MovesAnswer
	if rec := get(); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &a) != nil || a.Host != "alpha" || a.Group != "a" || len(a.Moves) != 1 || a.Moves[0].To != "gitea/gitea:28.3.2" {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if err = ErrNotAllowed; get().Code != http.StatusForbidden {
		t.Error("a host that is no backup of the group")
	}
	err = nil
	s.Auth = device("alpha")
	if rec := get(); rec.Code != http.StatusForbidden {
		t.Errorf("a device: %d", rec.Code)
	}
}
