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
	asked []string
	err   error
}

func (f *fakeSyncer) SyncStandby(_ context.Context, group, caller string) (json.RawMessage, error) {
	f.asked = append(f.asked, group+" "+caller)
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
	f.err = errors.New("group a is not idle: plan p1 is running")
	if rec := post(s, `{"group":"a"}`, true); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not idle") {
		t.Errorf("a sync that must not run now says why: %d %s", rec.Code, rec.Body)
	}
	s2, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	if rec := post(s2, `{"group":"a"}`, true); rec.Code != http.StatusForbidden {
		t.Errorf("a host that is no group's backup: %d", rec.Code)
	}
}
