// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// nowSource is a replica source for one service, sent to alpha only, that takes a generation when asked.
type nowSource struct {
	taken []string
	err   error
}

func (n *nowSource) Allowed(service, host string) bool { return service == "gitea" && host == "alpha" }
func (n *nowSource) Current(string) *replicate.Index   { return nil }
func (n *nowSource) Status() []map[string]any          { return nil }
func (n *nowSource) Tree(context.Context, string, string) (*replicate.TreeManifest, error) {
	return nil, errors.New("no")
}
func (n *nowSource) Open(string, string, string) (*os.File, replicate.Snapshot, error) {
	return nil, replicate.Snapshot{}, errors.New("no")
}
func (n *nowSource) OpenTreeFile(string, string, string) (*os.File, replicate.Entry, error) {
	return nil, replicate.Entry{}, errors.New("no")
}
func (n *nowSource) TakeNow(_ context.Context, service string) (*replicate.Index, error) {
	n.taken = append(n.taken, service)
	return &replicate.Index{Service: service, Gen: "g1"}, n.err
}

// docs/rollout/gitea-move.md P2: a move asks the stopped home for its last copy now. Signed, and only by a host the service's replica goes to.
func TestAGenerationIsTakenNowOnlyForAFallbackThatSigns(t *testing.T) {
	k, pub := keyFor(t)
	s, _ := signedServer(t, map[string][]ed25519.PublicKey{"alpha": {pub}})
	src := &nowSource{}
	s.Replica, s.Snapshot = src, src
	post := func(path string, sign bool) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		if sign {
			k.SignRequest(req, []byte("{}"), "alpha", "beta", time.Now())
		}
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post("/v1/replica/gitea/now", true); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"gen": "g1"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := post("/v1/replica/gitea/now", false); rec.Code == http.StatusOK {
		t.Error("unsigned: taken")
	}
	if rec := post("/v1/replica/memos/now", true); rec.Code != http.StatusForbidden {
		t.Errorf("a service not sent to the caller: %d", rec.Code)
	}
	src.err = errors.New("gitea.db: locked")
	if rec := post("/v1/replica/gitea/now", true); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "locked") {
		t.Errorf("a generation that misses a subject: %d %s", rec.Code, rec.Body)
	}
	if len(src.taken) != 2 {
		t.Errorf("only the allowed, signed requests reached the owner: %v", src.taken)
	}
}
