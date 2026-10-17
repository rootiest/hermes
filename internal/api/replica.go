// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"log"
	"net/http"
	"os"

	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// ReplicaSource is what serves a fallback its snapshots (docs/m3.md). *replicate.Owner implements it.
type ReplicaSource interface {
	Allowed(service, host string) bool
	Current(service string) *replicate.Index
	Open(service, gen, name string) (*os.File, replicate.Snapshot, error)
	Status() []map[string]any
}

// caller identifies the request and writes the refusal itself when it cannot.
func (s *Server) caller(w http.ResponseWriter, r *http.Request) (Identity, bool) {
	id, ok := s.Auth.Identify(r)
	if !ok {
		log.Printf("api: refused %s from %s", r.URL.Path, r.RemoteAddr)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
	}
	return id, ok
}

// replicaStatus lists what this host snapshots for its fallbacks. Any caller the API knows may read it; it says nothing that is not in the manifest.
func (s *Server) replicaStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	if s.Replica == nil {
		writeJSON(w, http.StatusOK, map[string]any{"host": s.Self, "services": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"host": s.Self, "services": s.Replica.Status()})
}

// fallbackOnly identifies the caller and lets it through only when it is a host the manifest names as one of the service's fallbacks. Everyone else, a device
// included, and every service this host does not snapshot, gets the same refusal, so the answer reveals nothing.
func (s *Server) fallbackOnly(w http.ResponseWriter, r *http.Request, service string) bool {
	id, ok := s.caller(w, r)
	if !ok {
		return false
	}
	if s.Replica == nil || id.Kind != "host" || !s.Replica.Allowed(service, id.Name) {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return false
	}
	return true
}

// replicaIndex answers with the newest generation of a service: what was snapshotted together, and when.
func (s *Server) replicaIndex(w http.ResponseWriter, r *http.Request) {
	service := r.PathValue("service")
	if !s.fallbackOnly(w, r, service) {
		return
	}
	idx := s.Replica.Current(service)
	if idx == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no snapshot yet"})
		return
	}
	writeJSON(w, http.StatusOK, idx)
}

// replicaFile streams one snapshot. Range requests are honoured, so a large copy can be resumed.
func (s *Server) replicaFile(w http.ResponseWriter, r *http.Request) {
	service, gen, name := r.PathValue("service"), r.PathValue("gen"), r.PathValue("name")
	if !s.fallbackOnly(w, r, service) {
		return
	}
	f, sn, err := s.Replica.Open(service, gen, name)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such snapshot"})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot read the snapshot"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Hermes-SHA256", sn.SHA256)
	http.ServeContent(w, r, sn.Name, st.ModTime(), f)
}
