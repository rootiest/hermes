// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
)

// StandbySyncer is a first backup's side of a home's update (docs/m4.md, "Updating the home"): it pulls the images the home of group runs now, as
// `hermes update services --sync-standby` does, and answers with what it did. ErrNotAllowed when caller is not the group's home or this host not its
// first backup; another error when the sync must not run now (the group is not idle, the kill switch) or could not.
type StandbySyncer interface {
	SyncStandby(ctx context.Context, group, caller string) (json.RawMessage, error)
}

// syncPost handles POST /v1/update/sync: the home of a group, having updated a service, asks the group's first backup to follow it. Signed, as a
// receive is: it changes which image a promotion would start here. It answers when the sync is done (a pull can take minutes).
func (s *Server) syncPost(w http.ResponseWriter, r *http.Request) {
	body, id, ok := s.signedHostBody(w, r, s.Sync != nil)
	if !ok {
		return
	}
	var req struct {
		Group string `json:"group"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Group == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a sync request is {\"group\": ...}"})
		return
	}
	out, err := s.Sync.SyncStandby(r.Context(), req.Group, id.Name)
	switch {
	case errors.Is(err, ErrNotAllowed):
		log.Printf("api: refused %s from %s: %v", r.URL.Path, id.Name, err)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
	case err != nil:
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		log.Printf("api: %s asked for group %s's standby to follow it: synced", id.Name, req.Group)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}
}
