// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// reachCache is how long a ping result is reused, so that the endpoint cannot be used to send pings in a loop.
const reachCache = 20 * time.Second

// Reacher pings a tailnet address; nil when it answered.
type Reacher func(ctx context.Context, addr string) error

type reachResult struct {
	at        time.Time
	reachable bool
}

type reachCacheMap struct {
	mu   sync.Mutex
	last map[string]reachResult
}

// reach is the second opinion (docs/rollout/failover.md, M4d): whether this host reaches another host of the manifest over the tailnet now. Only a host may ask
// (a decider about to count a home as down), and only about a host of the manifest.
func (s *Server) reach(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if id.Kind != "host" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only a host may ask for a second opinion"})
		return
	}
	target := r.URL.Query().Get("target")
	h, known := s.Manifest.Hosts[target]
	if !known || target == s.Self {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "target must be another host of the manifest"})
		return
	}
	if s.Reach == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this host gives no second opinion"})
		return
	}
	s.reachMu.mu.Lock()
	if s.reachMu.last == nil {
		s.reachMu.last = map[string]reachResult{}
	}
	res, cached := s.reachMu.last[target]
	s.reachMu.mu.Unlock()
	if !cached || time.Since(res.at) > reachCache {
		res = reachResult{at: time.Now(), reachable: s.Reach(r.Context(), h.Tailnet) == nil}
		s.reachMu.mu.Lock()
		s.reachMu.last[target] = res
		s.reachMu.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]any{"host": s.Self, "target": target, "reachable": res.reachable, "at": res.at.UTC()})
}
