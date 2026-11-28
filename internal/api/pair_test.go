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

type fakePairAgent struct {
	reqs     []PairRequest
	callers  []string
	canceled []bool
	err      error
}

func (f *fakePairAgent) Pair(ctx context.Context, caller string, req PairRequest) (json.RawMessage, error) {
	f.reqs, f.callers = append(f.reqs, req), append(f.callers, caller)
	f.canceled = append(f.canceled, ctx.Done() != nil)
	if f.err != nil {
		return nil, f.err
	}
	return json.RawMessage(`{"phase":"` + req.Phase + `"}`), nil
}

func TestThePairRequestIsSignedAndChecked(t *testing.T) {
	k, pub := keyFor(t)
	s, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	f := &fakePairAgent{}
	s.Pair = f
	post := func(s *Server, body string, signed bool) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, "/v1/update/pair", strings.NewReader(body)).WithContext(ctx)
		if signed {
			k.SignRequest(req, []byte(body), "alpha", "beta", time.Now())
		}
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post(s, `{"service":"ntfy","phase":"plan"}`, true); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"phase":"plan"`) ||
		len(f.reqs) != 1 || f.callers[0] != "alpha" {
		t.Fatalf("a signed plan request reaches the agent: %d %s %v", rec.Code, rec.Body, f.callers)
	}
	if !f.canceled[0] {
		t.Error("a plan is canceled with its request")
	}
	if rec := post(s, `{"service":"ntfy","phase":"plan"}`, false); rec.Code == http.StatusOK || len(f.reqs) != 1 {
		t.Errorf("unsigned: %d", rec.Code)
	}
	prepare := `{"service":"ntfy","phase":"prepare","pair":"pair-ntfy-20261127T030405","hosts":["atlas","heracles"],"items":[{"service":"ntfy"}],"budget":3600,"hold":true}`
	if rec := post(s, prepare, true); rec.Code != http.StatusOK {
		t.Fatalf("prepare: %d %s", rec.Code, rec.Body)
	}
	if r := f.reqs[len(f.reqs)-1]; !r.Hold || r.Budget != 3600 || len(r.Hosts) != 2 || len(r.Items) == 0 || f.canceled[len(f.canceled)-1] {
		t.Errorf("prepare reaches the agent whole, and is not canceled with its request: %+v", r)
	}
	big := `{"service":"ntfy","phase":"apply","pair":"pair-ntfy-20261127T030405","items":[{"service":"ntfy","detail":"` + strings.Repeat("x", 20<<10) + `"}]}`
	if rec := post(s, big, true); rec.Code != http.StatusOK {
		t.Errorf("a copy's items are more than 4 KB: %d %s", rec.Code, rec.Body)
	}
	for _, b := range []string{
		`{}`, `not json`, `{"service":"ntfy","phase":"plan","x":1}`,
		`{"service":"ntfy","phase":"dance"}`,
		`{"service":"ntfy","phase":"apply","items":[{}]}`,                                                                        // no pair id
		`{"service":"ntfy","phase":"apply","pair":"pair-livesync-20261127T030405","items":[{}]}`,                                 // another service's
		`{"service":"ntfy","phase":"apply","pair":"pair-ntfy-20261127T030405"}`,                                                  // no items
		`{"service":"ntfy","phase":"prepare","pair":"pair-ntfy-20261127T030405","items":[{}],"hosts":["a","b"]}`,                 // no budget
		`{"service":"ntfy","phase":"prepare","pair":"pair-ntfy-20261127T030405","items":[{}],"hosts":["a","b"],"budget":999999}`, // over a day
		`{"service":"ntfy","phase":"prepare","pair":"pair-ntfy-20261127T030405","items":[{}],"hosts":["a"],"budget":60}`,         // one host
	} {
		if rec := post(s, b, true); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", b, rec.Code, rec.Body)
		}
	}
	if rec := post(s, `{"service":"ntfy","phase":"release","pair":"pair-ntfy-20261127T030405","keep":true}`, true); rec.Code != http.StatusOK || !f.reqs[len(f.reqs)-1].Keep {
		t.Errorf("release: %d %s", rec.Code, rec.Body)
	}
	f.err = errors.New("the kill switch is set")
	if rec := post(s, `{"service":"ntfy","phase":"plan"}`, true); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "kill switch") {
		t.Errorf("a phase that must not run says why: %d %s", rec.Code, rec.Body)
	}
	f.err = ErrNotAllowed
	if rec := post(s, `{"service":"ntfy","phase":"plan"}`, true); rec.Code != http.StatusForbidden {
		t.Errorf("not allowed: %d", rec.Code)
	}
	s2, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	if rec := post(s2, `{"service":"ntfy","phase":"plan"}`, true); rec.Code != http.StatusForbidden {
		t.Errorf("a host that runs no pair: %d", rec.Code)
	}
}
