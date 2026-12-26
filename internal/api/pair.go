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
	"regexp"
	"time"
)

// PairAgent is one copy's side of a live pair's update (hermes #310; docs/rollout/failover.md, "Updating a live pair"): the host that runs the pair update
// asks every other copy to plan, prepare, update, roll back and release its own copy, in that order, and each copy does it with its own Docker,
// state database, kill switch and maintenance window. ErrNotAllowed when caller and this host are not both live hosts of a pair that can be
// updated together; another error when the phase must not run now or failed (the answer then says why).
type PairAgent interface {
	Pair(ctx context.Context, caller string, req PairRequest) (json.RawMessage, error)
}

// The phases of a pair update, in the order the host that runs it asks for them.
const (
	PairPlan     = "plan"     // the copy's plan of the service here (changes nothing)
	PairPrepare  = "prepare"  // plan the copy here again, claim the service, open the window, hold the replica's installs (a receiver), archive the data, pull and read the images
	PairApply    = "apply"    // update the copy (the plan, archive, health check and rollback of any update)
	PairRollback = "rollback" // take back a copy whose update committed, because a copy after it failed
	PairRelease  = "release"  // end the claim, the hold and the window (keep: leave them to end by themselves, something needs a person)
)

// PairRequest is the body of POST /v1/update/pair.
type PairRequest struct {
	Service string `json:"service"`
	Phase   string `json:"phase"`
	// Pair is the pair update's ID (pair-<service>-<time>): every phase but plan.
	Pair string `json:"pair,omitempty"`
	// Hosts are the pair's copies in the order they are updated (prepare: the window's reason names them).
	Hosts []string `json:"hosts,omitempty"`
	// Items are this copy's items as its plan gave them (prepare, apply and rollback). The copy follows its own plan: it only compares these with
	// the one it makes when it is prepared, and refuses a prepare or an apply that names anything else.
	Items json.RawMessage `json:"items,omitempty"`
	// Budget is how long the pair update may take, in seconds (prepare: the window, the claim and the hold end by themselves after it).
	Budget int64 `json:"budget,omitempty"`
	// Hold has a receiver of the replica hold its installs of the service until the release (prepare).
	Hold bool `json:"hold,omitempty"`
	// Keep leaves the claim, the hold and the window to end by themselves (release, after a failure that needs a person).
	Keep bool `json:"keep,omitempty"`
}

var pairID = regexp.MustCompile(`^pair-[a-z0-9][a-z0-9_.-]*-\d{8}T\d{6}$`)

// maxPairBody bounds a pair request: a copy's items, each with its versions and release notes, are more than a receive's 4 KB.
const maxPairBody = 256 << 10

// maxPairBudget is the longest a pair update may hold a host's window, claim and replica: a maintenance window's limit.
const maxPairBudget = 24 * time.Hour

// Check says what is wrong with the request ("" when nothing is).
func (r PairRequest) Check() string {
	switch {
	case r.Service == "":
		return "a pair request names its service"
	case r.Phase != PairPlan && r.Phase != PairPrepare && r.Phase != PairApply && r.Phase != PairRollback && r.Phase != PairRelease:
		return "phase is plan, prepare, apply, rollback or release"
	case r.Phase != PairPlan && (!pairID.MatchString(r.Pair) || r.Pair[len("pair-"):len(r.Pair)-len("-20060102T150405")] != r.Service):
		return "pair is the pair update's id, pair-<service>-<time>"
	case (r.Phase == PairPrepare || r.Phase == PairApply || r.Phase == PairRollback) && len(r.Items) == 0:
		return r.Phase + " needs the copy's items"
	case r.Phase == PairPrepare && (r.Budget <= 0 || time.Duration(r.Budget)*time.Second > maxPairBudget || len(r.Hosts) < 2):
		return "prepare needs a budget (seconds, at most a day) and the pair's hosts"
	}
	return ""
}

// pairPost handles POST /v1/update/pair: another live host of a pair, running its update, asks this host to do one phase for its copy. Signed,
// as a receive is: it stops, archives and recreates a service here. It answers when the phase is done (an update's health wait takes minutes).
func (s *Server) pairPost(w http.ResponseWriter, r *http.Request) {
	body, id, ok := s.signedHostBodyUpTo(w, r, s.Pair != nil, maxPairBody)
	if !ok {
		return
	}
	var req PairRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a pair request is {\"service\": ..., \"phase\": ..., \"pair\": ...}"})
		return
	}
	if why := req.Check(); why != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": why})
		return
	}
	// a phase that changes containers is not stopped halfway by a caller that went away: undone on a canceled context it would fail, and leave a
	// plan that needs a person (the update task does the same)
	ctx := r.Context()
	if req.Phase != PairPlan {
		ctx = context.WithoutCancel(ctx)
	}
	out, err := s.Pair.Pair(ctx, id.Name, req)
	switch {
	case errors.Is(err, ErrNotAllowed):
		log.Printf("api: refused %s %s of %s from %s: %v", r.URL.Path, req.Phase, req.Service, id.Name, err)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
	case err != nil:
		log.Printf("api: %s asked for the %s of %s's copy here (%s): %v", id.Name, req.Phase, req.Service, req.Pair, err)
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		log.Printf("api: %s asked for the %s of %s's copy here (%s): done", id.Name, req.Phase, req.Service, req.Pair)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}
}
