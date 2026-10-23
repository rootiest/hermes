// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"
)

// EdgeChecker fetches a live target's check URL at an edge's public address: whether it serves, and what it answered.
type EdgeChecker func(ctx context.Context, check, public string) (bool, string)

type edgeResult struct {
	at     time.Time
	serves bool
	status string
}

type edgeCacheMap struct {
	mu   sync.Mutex
	last map[string]edgeResult
}

// edge is a witness's view of a live target's edge (docs/flip.md, step 2): whether this host gets an answer from that host's public address for
// the target's check. Only a host may ask, and only about a live target of the manifest and one of its hosts: the URL and the address are this
// host's manifest's, never the caller's. A result is reused for 20 s, as /v1/reach's.
func (s *Server) edge(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if id.Kind != "host" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only a host may ask about an edge"})
		return
	}
	target, host := r.URL.Query().Get("target"), r.URL.Query().Get("host")
	t, known := s.Manifest.DNS.Target(target)
	if !known || len(t.Hosts) == 0 || !slices.Contains(t.Hosts, host) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "target must be a live target of the manifest, and host one of its hosts"})
		return
	}
	if s.EdgeCheck == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this host checks no edges"})
		return
	}
	key := target + " " + host
	s.edgeMu.mu.Lock()
	if s.edgeMu.last == nil {
		s.edgeMu.last = map[string]edgeResult{}
	}
	res, cached := s.edgeMu.last[key]
	s.edgeMu.mu.Unlock()
	if !cached || time.Since(res.at) > reachCache {
		serves, status := s.EdgeCheck(r.Context(), t.Check, s.Manifest.Hosts[host].Public)
		res = edgeResult{at: time.Now(), serves: serves, status: status}
		s.edgeMu.mu.Lock()
		s.edgeMu.last[key] = res
		s.edgeMu.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]any{"host": s.Self, "target": target, "edge": host, "serves": res.serves, "status": res.status, "at": res.at.UTC()})
}
