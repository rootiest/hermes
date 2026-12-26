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
	"strings"
)

// StandbySyncer is a first backup's side of a home's update (docs/rollout/failover.md, "Updating the home"): it pulls the images the home of group runs now, as
// `hermes update services --sync-standby` does, and answers with what it did. ErrNotAllowed when caller is not the group's home or this host not its
// first backup; another error when the sync must not run now (the group is not idle, the kill switch) or could not.
//
// updated is the image the home has just updated a service to, when the request names it (nil from a home whose Hermes predates it): the backup
// takes it as the home's image for that reference whatever the home's catalog lists, since the catalog is refreshed by the home's scans, not by
// the update, and can still list the old container when the request arrives (hermes #259).
//
// req.Move, when set, is the home's move of a service's compose tag (hermes #277): the backup moves its own compose file the same way before it
// pulls. With req.Check it only says whether it could (nil error, nothing changed), so that the home refuses a move a backup cannot follow before
// it changes anything.
type StandbySyncer interface {
	SyncStandby(ctx context.Context, caller string, req SyncRequest) (json.RawMessage, error)
}

// SyncImage is the image the home runs a service on right after updating it: the compose file's reference (normalized), the image ID and the
// repository@sha256 references it was pulled as.
type SyncImage struct {
	Service string   `json:"service"`
	Ref     string   `json:"ref"`
	ID      string   `json:"id"`
	Digests []string `json:"digests,omitempty"`
}

// SyncRequest is the body of POST /v1/update/sync. Updated is optional: a backup whose Hermes predates it refuses the field (400, an unknown
// field), and the home then asks again without it.
type SyncRequest struct {
	Group   string     `json:"group"`
	Updated *SyncImage `json:"updated,omitempty"`
	Move    *SyncMove  `json:"move,omitempty"`
	Check   bool       `json:"check,omitempty"` // only whether Move could be followed: nothing is changed or pulled
}

// SyncMove is a compose tag the home moved (or is about to): the compose service's image, as the home's compose file wrote it before (From) and
// after (To). A backup whose own compose file names From moves it to To; one that names To already has nothing to move; anything else is refused.
type SyncMove struct {
	Service string `json:"service"`
	Compose string `json:"compose"`
	From    string `json:"from"`
	To      string `json:"to"`
}

// syncPost handles POST /v1/update/sync: the home of a group, having updated a service, asks the group's first backup to follow it. Signed, as a
// receive is: it changes which image a promotion would start here. It answers when the sync is done (a pull can take minutes).
func (s *Server) syncPost(w http.ResponseWriter, r *http.Request) {
	body, id, ok := s.signedHostBody(w, r, s.Sync != nil)
	if !ok {
		return
	}
	var req SyncRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Group == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a sync request is {\"group\": ..., \"updated\": {...}}"})
		return
	}
	if u := req.Updated; u != nil && (u.Service == "" || u.Ref == "" || !strings.HasPrefix(u.ID, "sha256:")) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "updated needs a service, a ref and an image id (sha256:...)"})
		return
	}
	if mv := req.Move; (mv != nil && (mv.Service == "" || mv.Compose == "" || mv.From == "" || mv.To == "")) || (req.Check && mv == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "move needs a service, a compose service, from and to (check needs a move)"})
		return
	}
	out, err := s.Sync.SyncStandby(r.Context(), id.Name, req)
	switch {
	case errors.Is(err, ErrNotAllowed):
		log.Printf("api: refused %s from %s: %v", r.URL.Path, id.Name, err)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
	case err != nil:
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		if req.Check {
			log.Printf("api: %s asked whether group %s's standby can follow its move of %s: it can", id.Name, req.Group, req.Move.Service)
		} else {
			log.Printf("api: %s asked for group %s's standby to follow it: synced", id.Name, req.Group)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}
}

// MovesReader is a home's list of the moves of a compose tag in group that caller, one of its backups, has not followed yet (docs/rollout/failover.md,
// "A group's backups follow a move"). ErrNotAllowed when this host is not the group's home or caller not one of its backups.
type MovesReader func(ctx context.Context, caller, group string) ([]SyncMove, error)

// MovesAnswer is what GET /v1/update/moves/{group} answers.
type MovesAnswer struct {
	Host  string     `json:"host"`
	Group string     `json:"group"`
	Moves []SyncMove `json:"moves"`
}

// movesGet handles GET /v1/update/moves/{group}: a backup that syncs asks the home which moves of a compose tag it missed. It changes nothing.
func (s *Server) movesGet(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if s.Moves == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "this host is no group's home"})
		return
	}
	group := r.PathValue("group")
	var moves []SyncMove
	err := ErrNotAllowed
	if id.Kind == "host" {
		moves, err = s.Moves(r.Context(), id.Name, group)
	}
	switch {
	case errors.Is(err, ErrNotAllowed):
		log.Printf("api: refused %s from %s: %v", r.URL.Path, id.Name, err)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, MovesAnswer{Host: s.Self, Group: group, Moves: moves})
	}
}
