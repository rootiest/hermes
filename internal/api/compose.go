// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
)

// ComposeAnswer is what GET /v1/compose/{service} answers: the service's compose here, each key hashed (standby.Hashes), never a value.
type ComposeAnswer struct {
	Host    string            `json:"host"`
	Service string            `json:"service"`
	Hashes  map[string]string `json:"hashes"`
}

// ComposeHasher hashes the keys of the compose of a service this host is the home of; nil hashes (and no error) when it is not.
type ComposeHasher func(ctx context.Context, service string) (map[string]string, error)

// composeGet handles GET /v1/compose/{service}: a backup of the service compares its compose with the home's (docs/rollout/second-backup.md, "Compose drift").
func (s *Server) composeGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	service := r.PathValue("service")
	if s.ComposeHashes == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "this host hashes no compose"})
		return
	}
	h, err := s.ComposeHashes(r.Context(), service)
	switch {
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	case h == nil:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "this host is not the home of " + service})
	default:
		writeJSON(w, http.StatusOK, ComposeAnswer{Host: s.Self, Service: service, Hashes: h})
	}
}
