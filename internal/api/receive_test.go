// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
)

type fakeReceiver struct{ asked []string }

func (f *fakeReceiver) Receive(group, caller, ref string) (ReceiveStatus, error) {
	f.asked = append(f.asked, group+" "+caller+" "+ref)
	if caller != "alpha" {
		return ReceiveStatus{}, ErrNotAllowed
	}
	return ReceiveStatus{Plan: group + "-receive-" + ref, Status: "starting"}, nil
}

func (f *fakeReceiver) Status(group, caller, ref string) (ReceiveStatus, error) {
	if caller != "alpha" {
		return ReceiveStatus{}, ErrNotAllowed
	}
	return ReceiveStatus{Plan: group + "-receive-" + ref, Status: "running", Done: 3, Steps: 9}, nil
}

func TestTheReceiveRequestMustBeSignedAlways(t *testing.T) {
	k, pub := keyFor(t)
	other, _ := keyFor(t)
	keys := map[string][]ed25519.PublicKey{"alpha": {pub}}
	s, _ := signedServer(t, keys)
	f := &fakeReceiver{}
	s.Receive = f
	body := `{"group":"a","ref":"a-failback-1"}`
	post := func(s *Server, body string, k *hostkey.Key, signer string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/failover/receive", strings.NewReader(body))
		if k != nil {
			k.SignRequest(req, []byte(body), signer, "beta", time.Now())
		}
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	rec := post(s, body, k, "alpha")
	var st ReceiveStatus
	json.Unmarshal(rec.Body.Bytes(), &st)
	if rec.Code != http.StatusAccepted || st.Plan != "a-receive-a-failback-1" || len(f.asked) != 1 || f.asked[0] != "a alpha a-failback-1" {
		t.Fatalf("signed by the backup: %d %s %v", rec.Code, rec.Body, f.asked)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"unsigned":             post(s, body, nil, ""),
		"signed with another":  post(s, body, other, "alpha"),
		"signed as another":    post(s, body, k, "gamma"),
		"no keys for the host": post(func() *Server { s2, _ := signedServer(t, nil); s2.Receive = f; return s2 }(), body, k, "alpha"),
	} {
		if rec.Code == http.StatusAccepted {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(f.asked) != 1 {
		t.Errorf("nothing refused reached the receiver: %v", f.asked)
	}
	// no verifier on this host: refused rather than let through
	s3, _ := signedServer(t, keys)
	s3.Receive, s3.Signed = f, nil
	if rec := post(s3, body, k, "alpha"); rec.Code != http.StatusForbidden {
		t.Errorf("without a verifier: %d", rec.Code)
	}
	// a device, even signed: refused
	s4, _ := signedServer(t, keys)
	s4.Receive, s4.Auth = f, device("phone")
	if rec := post(s4, body, k, "alpha"); rec.Code != http.StatusForbidden {
		t.Errorf("a device: %d", rec.Code)
	}
	// a bad body
	for _, b := range []string{`{"group":"a"}`, `{"group":"a","ref":"x","more":1}`, `nope`} {
		if rec := post(s, b, k, "alpha"); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", b, rec.Code)
		}
	}
	// the receiver refuses a host that is not the group's backup
	s5, _ := signedServer(t, map[string][]ed25519.PublicKey{"gamma": {pub}})
	s5.Receive, s5.Auth = f, host("gamma")
	if rec := post(s5, body, k, "gamma"); rec.Code != http.StatusForbidden {
		t.Errorf("not a backup: %d", rec.Code)
	}
}

func TestTheReceiveStatus(t *testing.T) {
	s, _ := signedServer(t, nil)
	s.Receive = &fakeReceiver{}
	get := func(s *Server) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/failover/receive/a/a-failback-1", nil))
		return rec
	}
	rec := get(s)
	var st ReceiveStatus
	json.Unmarshal(rec.Body.Bytes(), &st)
	if rec.Code != http.StatusOK || st.Status != "running" || st.Done != 3 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	s.Auth = host("gamma")
	if rec := get(s); rec.Code != http.StatusForbidden {
		t.Errorf("another host: %d", rec.Code)
	}
	s.Auth = device("alpha") // a device named like the backup is still not a host
	if rec := get(s); rec.Code != http.StatusForbidden {
		t.Errorf("a device: %d", rec.Code)
	}
	s.Receive = nil
	s.Auth = host("alpha")
	if rec := get(s); rec.Code != http.StatusForbidden {
		t.Errorf("a host that receives nothing: %d", rec.Code)
	}
}

type fakeQuiescer struct{ asked []string }

func (f *fakeQuiescer) Quiesce(group, caller, ref string, start bool) (ReceiveStatus, error) {
	f.asked = append(f.asked, group+" "+caller+" "+ref+" "+map[bool]string{false: "stop", true: "start"}[start])
	if caller != "alpha" {
		return ReceiveStatus{}, ErrNotAllowed
	}
	return ReceiveStatus{Plan: group + "-quiesce-" + ref, Status: "starting"}, nil
}

func (f *fakeQuiescer) QuiesceStatus(group, caller, ref string, start bool) (ReceiveStatus, error) {
	if caller != "alpha" {
		return ReceiveStatus{}, ErrNotAllowed
	}
	return ReceiveStatus{Plan: group + "-quiesce-" + ref, Status: "running"}, nil
}

func TestTheQuiesceRequestIsSignedAndAsksForAStopOrAStart(t *testing.T) {
	k, pub := keyFor(t)
	s, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	f := &fakeQuiescer{}
	s.Quiesce = f
	post := func(s *Server, body string, signed bool) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/failover/quiesce", strings.NewReader(body))
		if signed {
			k.SignRequest(req, []byte(body), "alpha", "beta", time.Now())
		}
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post(s, `{"group":"a","ref":"q1","action":"stop"}`, true); rec.Code != http.StatusAccepted || len(f.asked) != 1 || f.asked[0] != "a alpha q1 stop" {
		t.Fatalf("a signed stop: %d %s %v", rec.Code, rec.Body, f.asked)
	}
	if rec := post(s, `{"group":"a","ref":"q1","action":"start"}`, true); rec.Code != http.StatusAccepted || f.asked[1] != "a alpha q1 start" {
		t.Fatalf("a signed start: %d %v", rec.Code, f.asked)
	}
	if rec := post(s, `{"group":"a","ref":"q1","action":"stop"}`, false); rec.Code == http.StatusAccepted || len(f.asked) != 2 {
		t.Errorf("unsigned: %d", rec.Code)
	}
	for _, b := range []string{`{"group":"a","ref":"q1"}`, `{"group":"a","ref":"q1","action":"restart"}`, `{"group":"a","ref":"q1","action":"stop","x":1}`} {
		if rec := post(s, b, true); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", b, rec.Code)
		}
	}
	s2, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	if rec := post(s2, `{"group":"a","ref":"q1","action":"stop"}`, true); rec.Code != http.StatusForbidden {
		t.Errorf("a host that quiesces nothing: %d", rec.Code)
	}
	// the status
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	if rec := get("/v1/failover/quiesce/a/q1?action=stop"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "running") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if rec := get("/v1/failover/quiesce/a/q1"); rec.Code != http.StatusBadRequest {
		t.Errorf("no action: %d", rec.Code)
	}
}
