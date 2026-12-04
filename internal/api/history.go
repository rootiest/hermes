// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"strconv"
	"time"
)

// historyLimit bounds how often a host may ask for a history: it reads the state database, and the witness asks once a week.
const historyLimit = 5 * time.Second

// history answers GET /v1/history?since=<unix seconds>: what this host recorded since then, for the witness's weekly digest (docs/digest.md). Only a
// host may ask; the owner's devices read the same with hermes tasks history and hermes notify log.
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if id.Kind != "host" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only a host may ask for a history"})
		return
	}
	if s.History == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this host keeps no history (no state database)"})
		return
	}
	sec, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	now := time.Now()
	if err != nil || sec <= 0 || time.Unix(sec, 0).After(now) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "since must be a time in the past, in unix seconds"})
		return
	}
	s.historyMu.Lock()
	if wait := historyLimit - now.Sub(s.historyAt); wait > 0 {
		s.historyMu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "a history was just served; ask again shortly"})
		return
	}
	s.historyAt = now
	s.historyMu.Unlock()
	h, err := s.History(r.Context(), time.Unix(sec, 0))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "reading the history: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, h)
}
