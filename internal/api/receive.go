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

// ReceiveInterrupted is the status of a plan a restart of the home's Hermes cut short: recorded as running, and run by nothing until the same
// request is sent again. A home from before it says "running" for such a plan.
const ReceiveInterrupted = "interrupted"

// ReceiveStatus is how a home's receive of a failback stands.
type ReceiveStatus struct {
	Plan   string `json:"plan"`
	Status string `json:"status"` // starting, running, done, undone, failed, refused (the plan could not start) or interrupted
	Done   int    `json:"done"`
	Steps  int    `json:"steps"`
	Error  string `json:"error,omitempty"`
}

// Receiver starts and reports a home's receive plans (docs/rollout/failover.md, M4d, E3c).
type Receiver interface {
	// Receive starts the receive of group's data that host caller (a backup of the group) asks for, named by ref, its own plan's id; asked
	// again, it resumes the plan or reports it. ErrNotAllowed when this host is not the group's home or caller not a backup of it.
	Receive(group, caller, ref string) (ReceiveStatus, error)
	// Status reports it.
	Status(group, caller, ref string) (ReceiveStatus, error)
}

// Quiescer stops and starts a home's services for a drill of a real group (docs/rollout/failover.md, M4e): the plans of failback.QuiescePlan and UnquiescePlan.
type Quiescer interface {
	// Quiesce starts the plan that stops group's services here (start false) or starts them again (start true) for host caller, a backup of the
	// group, named by ref; asked again it resumes the plan or reports it. ErrNotAllowed when this host is not the group's home or caller not a backup.
	Quiesce(group, caller, ref string, start bool) (ReceiveStatus, error)
	QuiesceStatus(group, caller, ref string, start bool) (ReceiveStatus, error)
}

// ErrNotAllowed is what a Receiver returns for a request it refuses.
var ErrNotAllowed = errors.New("not allowed")

const maxReceiveBody = 4 << 10

// receivePost handles POST /v1/failover/receive: a backup asks the home to take its group's data back. It must be a host, and the request must
// be signed by it, always (unlike a notification, nothing unsigned is let through: this replaces the home's data).
func (s *Server) receivePost(w http.ResponseWriter, r *http.Request) {
	body, id, ok := s.signedHostBody(w, r, s.Receive != nil)
	if !ok {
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

// signedHostBody reads a request that must come from a host and be signed by it, always (nothing unsigned is let through: these change what runs
// on this host), within the body limit.
func (s *Server) signedHostBody(w http.ResponseWriter, r *http.Request, have bool) ([]byte, Identity, bool) {
	return s.signedHostBodyUpTo(w, r, have, maxReceiveBody)
}

// signedHostBodyUpTo is signedHostBody for a request whose body may be up to limit bytes.
func (s *Server) signedHostBodyUpTo(w http.ResponseWriter, r *http.Request, have bool, limit int64) ([]byte, Identity, bool) {
	id, ok := s.caller(w, r)
	if !ok {
		return nil, id, false
	}
	if !have || id.Kind != "host" {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return nil, id, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading the request: " + err.Error()})
		return nil, id, false
	}
	if s.Signed == nil {
		log.Printf("api: refused %s from %s: this host cannot check signatures", r.URL.Path, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return nil, id, false
	}
	if err := s.Signed.Verify(r, body, id.Name); err != nil {
		log.Printf("api: refused %s from %s: %v", r.URL.Path, id.Name, err)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "signature: " + err.Error()})
		return nil, id, false
	}
	return body, id, true
}

// quiescePost handles POST /v1/failover/quiesce: the backup of a group asks the home to stop its services (action "stop") or to start them again
// ("start"), for a drill of a real group. Signed, as a receive is.
func (s *Server) quiescePost(w http.ResponseWriter, r *http.Request) {
	body, id, ok := s.signedHostBody(w, r, s.Quiesce != nil)
	if !ok {
		return
	}
	var req struct {
		Group  string `json:"group"`
		Ref    string `json:"ref"`
		Action string `json:"action"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Group == "" || req.Ref == "" || (req.Action != "stop" && req.Action != "start") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a quiesce request is {\"group\": ..., \"ref\": ..., \"action\": \"stop\"|\"start\"}"})
		return
	}
	st, err := s.Quiesce.Quiesce(req.Group, id.Name, req.Ref, req.Action == "start")
	s.receiveAnswer(w, r, id.Name, st, err, http.StatusAccepted)
}

// quiesceGet handles GET /v1/failover/quiesce/{group}/{ref}?action=stop|start: how that request stands.
func (s *Server) quiesceGet(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if s.Quiesce == nil || id.Kind != "host" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	action := r.URL.Query().Get("action")
	if action != "stop" && action != "start" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action is stop or start"})
		return
	}
	st, err := s.Quiesce.QuiesceStatus(r.PathValue("group"), id.Name, r.PathValue("ref"), action == "start")
	s.receiveAnswer(w, r, id.Name, st, err, http.StatusOK)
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
