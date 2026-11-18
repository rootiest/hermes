// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
)

// StatusRelay posts and withdraws notices on the status page for another host, with this host's token (docs/maintenance.md, "A notice on the status page").
type StatusRelay interface {
	// Noticer is what does it, made at each use so that the token is read then; an error says this host cannot.
	Noticer() (statuspage.Noticer, error)
}

// relayWait bounds the pages' answers, shorter than the asking host waits for this one.
const relayWait = 12 * time.Second

// statusRelay handles POST /v1/status/relay: a host with no status page token asking this one to post or withdraw its maintenance notice. Signed, as every write from a host
// is. A host may post only a notice whose id starts with its own name and that withdraws itself within statuspage.MaxRelayUntil, and withdraw only such ids; the notice is
// recorded as by that host, and wakes no app.
func (s *Server) statusRelay(w http.ResponseWriter, r *http.Request) {
	body, id, ok := s.signedHostBody(w, r, s.StatusRelay != nil)
	if !ok {
		return
	}
	var rq statuspage.RelayRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rq); err != nil || (rq.Post == nil) == (rq.Withdraw == "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `a relay request is {"post": <message>} or {"withdraw": "<id>"}`})
		return
	}
	refuse := func(why string) {
		log.Printf("api: refused %s from %s: %s", r.URL.Path, id.Name, why)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": why})
	}
	if rq.Post != nil {
		if err := statuspage.CheckRelayed(id.Name, *rq.Post, time.Now()); err != nil {
			refuse(err.Error())
			return
		}
		rq.Post.By, rq.Post.Wake = id.Name, false
	} else if !statuspage.OwnsNotice(id.Name, rq.Withdraw) {
		refuse("a host withdraws only its own notices")
		return
	}
	n, err := s.StatusRelay.Noticer()
	if err != nil {
		log.Printf("api: %s from %s: %v", r.URL.Path, id.Name, err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "this host cannot write on the status page"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), relayWait)
	defer cancel()
	var ans statuspage.NoticeResult
	if rq.Post != nil {
		ans = n.PostNotice(ctx, *rq.Post)
	} else {
		ans = n.WithdrawNotice(ctx, rq.Withdraw)
	}
	log.Printf("api: status relay for %s: %s", id.Name, ans.Text)
	writeJSON(w, http.StatusOK, ans)
}
