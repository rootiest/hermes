// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path"

	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// ReplicaSource is what serves a fallback its snapshots (docs/m3.md). *replicate.Owner implements it.
type ReplicaSource interface {
	Allowed(service, host string) bool
	Current(service string) *replicate.Index
	Open(service, gen, name string) (*os.File, replicate.Snapshot, error)
	Tree(ctx context.Context, service, name string) (*replicate.TreeManifest, error)
	OpenTreeFile(service, name, rel string) (*os.File, replicate.Entry, error)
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

// replicaTree describes a service's directory tree as it is now: every file with its size and hash. It can take a moment for a big tree the first time.
func (s *Server) replicaTree(w http.ResponseWriter, r *http.Request) {
	service, name := r.PathValue("service"), r.PathValue("name")
	if !s.fallbackOnly(w, r, service) {
		return
	}
	m, err := s.Replica.Tree(r.Context(), service, name)
	if err != nil {
		if errors.Is(err, replicate.ErrNoSuchTree) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such tree"})
			return
		}
		log.Printf("api: replica tree %s/%s: %v", service, name, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot describe the tree"})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// replicaTreeFile streams one file of a tree, named by the path query parameter. Only a file in the manifest the owner last served can be fetched.
func (s *Server) replicaTreeFile(w http.ResponseWriter, r *http.Request) {
	service, name := r.PathValue("service"), r.PathValue("name")
	if !s.fallbackOnly(w, r, service) {
		return
	}
	f, e, err := s.Replica.OpenTreeFile(service, name, r.URL.Query().Get("path"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such file"})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot read the file"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Hermes-SHA256", e.SHA256)
	http.ServeContent(w, r, path.Base(e.Path), st.ModTime(), f)
}
