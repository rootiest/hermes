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
	if group := r.URL.Query().Get("group"); group != "" {
		s.groupEdge(w, r, group)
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
	s.edgeAnswer(w, r, "target:"+target+" "+host, s.EdgeCheck, t.Check, s.Manifest.Hosts[host].Public, map[string]any{"target": target, "edge": host})
}

// groupEdge is a witness's view of a failover group's home (docs/flip.md, step 4): whether anything answers this host for the group's check URL at
// the home's public address, as the decider's own http check (a 5xx too). The URL and the address are this host's manifest's.
func (s *Server) groupEdge(w http.ResponseWriter, r *http.Request, group string) {
	g, known := s.Manifest.FailoverGroups[group]
	if !known || g.Check == nil || s.Manifest.Hosts[g.Home].Public == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "group must be a failover group of the manifest with a check"})
		return
	}
	if s.GroupCheck == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this host checks no group's home"})
		return
	}
	s.edgeAnswer(w, r, "group:"+group, s.GroupCheck, g.Check.URL, s.Manifest.Hosts[g.Home].Public, map[string]any{"group": group, "edge": g.Home})
}

// edgeAnswer fetches (or reuses for 20 s) one check and answers with it and what it was about.
func (s *Server) edgeAnswer(w http.ResponseWriter, r *http.Request, key string, check EdgeChecker, u, public string, about map[string]any) {
	s.edgeMu.mu.Lock()
	if s.edgeMu.last == nil {
		s.edgeMu.last = map[string]edgeResult{}
	}
	res, cached := s.edgeMu.last[key]
	s.edgeMu.mu.Unlock()
	if !cached || time.Since(res.at) > reachCache {
		serves, status := check(r.Context(), u, public)
		res = edgeResult{at: time.Now(), serves: serves, status: status}
		s.edgeMu.mu.Lock()
		s.edgeMu.last[key] = res
		s.edgeMu.mu.Unlock()
	}
	out := map[string]any{"host": s.Self, "serves": res.serves, "status": res.status, "at": res.at.UTC()}
	for k, v := range about {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}
