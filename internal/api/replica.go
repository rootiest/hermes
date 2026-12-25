// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// ReplicaSource is what serves a fallback its snapshots (docs/rollout/replication.md). *replicate.Owner implements it.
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
// included, and every service this host does not snapshot, gets the same refusal, so the answer reveals nothing. A fallback's signature is checked then.
func (s *Server) fallbackOnly(w http.ResponseWriter, r *http.Request, src ReplicaSource, service string) bool {
	id, ok := s.caller(w, r)
	if !ok {
		return false
	}
	if src == nil || id.Kind != "host" || !src.Allowed(service, id.Name) {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return false
	}
	return s.signedRead(w, r, id.Name)
}

// replicaSource is the source a route serves: this host's replicas, or what it lends during a failback. A nil source refuses everything.
type replicaSource func(*Server) ReplicaSource

func ownReplicas(s *Server) ReplicaSource {
	if s.Replica == nil {
		return nil
	}
	return s.Replica
}

func lent(s *Server) ReplicaSource {
	if s.Lend == nil {
		return nil
	}
	return s.Lend
}

// replicaIndex answers with the newest generation of a service: what was snapshotted together, and when.
func (s *Server) replicaIndex(from replicaSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.serveIndex(w, r, from(s)) }
}

func (s *Server) serveIndex(w http.ResponseWriter, r *http.Request, src ReplicaSource) {
	service := r.PathValue("service")
	if !s.fallbackOnly(w, r, src, service) {
		return
	}
	idx := src.Current(service)
	if idx == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no snapshot yet"})
		return
	}
	writeJSON(w, http.StatusOK, idx)
}

// replicaFile streams one snapshot, compressed for a caller that takes gzip. Range requests are honoured, on the plain file, so a large copy can be resumed.
func (s *Server) replicaFile(from replicaSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.serveFile(w, r, from(s)) }
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, src ReplicaSource) {
	service, gen, name := r.PathValue("service"), r.PathValue("gen"), r.PathValue("name")
	if !s.fallbackOnly(w, r, src, service) {
		return
	}
	f, sn, err := src.Open(service, gen, name)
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
	w.Header().Set("X-Hermes-SHA256", sn.SHA256) // of the plain file, compressed or not
	if r.Method == http.MethodGet && r.Header.Get("Range") == "" && acceptsGzip(r) {
		sendGzip(w, f)
		return
	}
	http.ServeContent(w, r, sn.Name, st.ModTime(), f)
}

// sendGzip streams f compressed, at the fastest level: a database shrinks to about a quarter with it, and the slower ones gain little more. A copy that
// breaks off is left without gzip's trailer, so the caller's reader refuses it.
func sendGzip(w http.ResponseWriter, f io.Reader) {
	w.Header().Set("Content-Encoding", "gzip")
	z, _ := gzip.NewWriterLevel(w, gzip.BestSpeed) // it fails only for a level that does not exist
	if _, err := io.Copy(z, f); err != nil {
		return
	}
	z.Close()
}

// acceptsGzip says whether the caller takes a gzip answer: it names gzip, and not with a weight of zero.
func acceptsGzip(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept-Encoding") {
		for _, e := range strings.Split(v, ",") {
			name, param, _ := strings.Cut(e, ";")
			if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
				continue
			}
			q, weighted := strings.CutPrefix(strings.ToLower(strings.TrimSpace(param)), "q=")
			if !weighted {
				return true
			}
			n, err := strconv.ParseFloat(q, 64)
			return err == nil && n > 0
		}
	}
	return false
}

// replicaTree describes a service's directory tree as it is now: every file with its size and hash. It can take a moment for a big tree the first time.
func (s *Server) replicaTree(from replicaSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.serveTree(w, r, from(s)) }
}

func (s *Server) serveTree(w http.ResponseWriter, r *http.Request, src ReplicaSource) {
	service, name := r.PathValue("service"), r.PathValue("name")
	if !s.fallbackOnly(w, r, src, service) {
		return
	}
	m, err := src.Tree(r.Context(), service, name)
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
func (s *Server) replicaTreeFile(from replicaSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.serveTreeFile(w, r, from(s)) }
}

func (s *Server) serveTreeFile(w http.ResponseWriter, r *http.Request, src ReplicaSource) {
	service, name := r.PathValue("service"), r.PathValue("name")
	if !s.fallbackOnly(w, r, src, service) {
		return
	}
	f, e, err := src.OpenTreeFile(service, name, r.URL.Query().Get("path"))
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

// Snapshotter takes a generation of a service at once. *replicate.Owner implements it.
type Snapshotter interface {
	TakeNow(ctx context.Context, service string) (*replicate.Index, error)
}

// replicaNow handles POST /v1/replica/{service}/now: one of the service's fallbacks asks for a generation now, the stopped home's last copy for a
// planned move (docs/rollout/gitea-move.md). Signed, and only for a host the service's replica goes to; it answers with the new generation's index.
func (s *Server) replicaNow(w http.ResponseWriter, r *http.Request) {
	_, id, ok := s.signedHostBody(w, r, s.Snapshot != nil && s.Replica != nil)
	if !ok {
		return
	}
	service := r.PathValue("service")
	if !s.Replica.Allowed(service, id.Name) {
		log.Printf("api: refused %s for host %q", r.URL.Path, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	idx, err := s.Snapshot.TakeNow(r.Context(), service)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "index": idx})
		return
	}
	log.Printf("api: replica %s: generation %s taken now for %s", service, idx.Gen, id.Name)
	writeJSON(w, http.StatusOK, idx)
}
