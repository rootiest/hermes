// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
)

// Holder keeps this host's holds of the failover groups it decides (docs/rollout/second-backup.md, "A hold on every decider").
type Holder interface {
	// Hold is this host's hold of group, as its hold file says.
	Hold(group string) (failover.HoldWord, error)
	// SetHold writes (w.Held) or removes this host's hold of group, as caller, another of its deciders, asks. ErrNotAllowed when this host or
	// caller is not one of the group's deciders.
	SetHold(group, caller string, w failover.HoldWord) error
}

// HoldAnswer is what GET /v1/failover/hold/{group} answers: this host's hold of the group.
type HoldAnswer struct {
	Host  string `json:"host"`
	Group string `json:"group"`
	failover.HoldWord
}

// holdGet handles GET /v1/failover/hold/{group}: another decider of the group reads this host's hold, to hold as it does.
func (s *Server) holdGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	if s.Holds == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "this host holds no group"})
		return
	}
	group := r.PathValue("group")
	h, err := s.Holds.Hold(group)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, HoldAnswer{Host: s.Self, Group: group, HoldWord: h})
}

// holdPost handles POST /v1/failover/hold: another decider of the group, where a person ran hold or release, asks this host to hold the group
// too or to release it. Signed, as a receive is.
func (s *Server) holdPost(w http.ResponseWriter, r *http.Request) {
	body, id, ok := s.signedHostBody(w, r, s.Holds != nil)
	if !ok {
		return
	}
	var req struct {
		Group string `json:"group"`
		failover.HoldWord
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Group == "" || (req.Held && req.By == "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `a hold request is {"group": ..., "held": true, "why": ..., "at": ..., "by": ...} or {"group": ..., "held": false}`})
		return
	}
	switch err := s.Holds.SetHold(req.Group, id.Name, req.HoldWord); {
	case errors.Is(err, ErrNotAllowed):
		log.Printf("api: refused %s from %s: %v", r.URL.Path, id.Name, err)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	case req.Held:
		log.Printf("api: group %s held, as %s asks (held on %s: %s)", req.Group, id.Name, req.By, req.Why)
		writeJSON(w, http.StatusOK, HoldAnswer{Host: s.Self, Group: req.Group, HoldWord: req.HoldWord})
	default:
		log.Printf("api: group %s released, as %s asks", req.Group, id.Name)
		writeJSON(w, http.StatusOK, HoldAnswer{Host: s.Self, Group: req.Group})
	}
}
