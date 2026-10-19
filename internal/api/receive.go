// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
)

// ReceiveStatus is how a home's receive of a failback stands.
type ReceiveStatus struct {
	Plan   string `json:"plan"`
	Status string `json:"status"` // starting, running, done, undone, failed, or refused (the plan could not start)
	Done   int    `json:"done"`
	Steps  int    `json:"steps"`
	Error  string `json:"error,omitempty"`
}

// Receiver starts and reports a home's receive plans (docs/m4.md, M4d, E3c).
type Receiver interface {
	// Receive starts the receive of group's data that host caller (a backup of the group) asks for, named by ref, its own plan's id; asked
	// again, it resumes the plan or reports it. ErrNotAllowed when this host is not the group's home or caller not a backup of it.
	Receive(group, caller, ref string) (ReceiveStatus, error)
	// Status reports it.
	Status(group, caller, ref string) (ReceiveStatus, error)
}

// ErrNotAllowed is what a Receiver returns for a request it refuses.
var ErrNotAllowed = errors.New("not allowed")

const maxReceiveBody = 4 << 10

// receivePost handles POST /v1/failover/receive: a backup asks the home to take its group's data back. It must be a host, and the request must
// be signed by it, always (unlike a notification, nothing unsigned is let through: this replaces the home's data).
func (s *Server) receivePost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if s.Receive == nil || id.Kind != "host" {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxReceiveBody))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading the request: " + err.Error()})
		return
	}
	if s.Signed == nil {
		log.Printf("api: refused %s from %s: this host cannot check signatures", r.URL.Path, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	if err := s.Signed.Verify(r, body, id.Name); err != nil {
		log.Printf("api: refused %s from %s: %v", r.URL.Path, id.Name, err)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "signature: " + err.Error()})
		return
	}
	var req struct {
		Group string `json:"group"`
		Ref   string `json:"ref"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Group == "" || req.Ref == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a receive request is {\"group\": ..., \"ref\": ...}"})
		return
	}
	st, err := s.Receive.Receive(req.Group, id.Name, req.Ref)
	s.receiveAnswer(w, r, id.Name, st, err, http.StatusAccepted)
}

// receiveGet handles GET /v1/failover/receive/{group}/{ref}: the backup asks how its request stands. Hosts only; the Receiver refuses any
// other than the group's backups.
func (s *Server) receiveGet(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if s.Receive == nil || id.Kind != "host" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	st, err := s.Receive.Status(r.PathValue("group"), id.Name, r.PathValue("ref"))
	s.receiveAnswer(w, r, id.Name, st, err, http.StatusOK)
}

func (s *Server) receiveAnswer(w http.ResponseWriter, r *http.Request, caller string, st ReceiveStatus, err error, ok int) {
	switch {
	case errors.Is(err, ErrNotAllowed):
		log.Printf("api: refused %s from %s: %v", r.URL.Path, caller, err)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, ok, st)
	}
}
