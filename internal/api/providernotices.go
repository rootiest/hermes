// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import "net/http"

// providerNotices answers GET /v1/provider-notices: how this watcher's reading of the providers' feeds goes and what it told the owner, for the watchers that
// stand in for it and for a host that wants to know why it stopped (docs/provider-notices.md). Only a host may ask.
func (s *Server) providerNotices(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if id.Kind != "host" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only a host may ask for the provider notices"})
		return
	}
	if s.ProviderNotices == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this host does not watch the providers' notices"})
		return
	}
	st, err := s.ProviderNotices(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}
