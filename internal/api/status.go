// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"log"
	"net/http"
)

// StatusCommander carries out the Mattermost command that writes on the status page (docs/status-messages.md).
type StatusCommander interface {
	// CheckToken says whether the token Mattermost sent is the slash command's.
	CheckToken(token string) bool
	// Run carries out one line of the command for the named person and returns the answer.
	Run(ctx context.Context, line, by string) string
}

const maxStatusCommandBody = 64 << 10

// statusMattermost handles POST /v1/status/mattermost: the slash command. Three things must hold: the Mattermost server makes the call, so the caller is a host the
// manifest names as that server; the token is the command's; and the person typing is one the notifier lists. The first two failing is not a person's mistake and gets a
// plain 403; the last is told to them, and only them.
func (s *Server) statusMattermost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if s.StatusCommand == nil || id.Kind != "host" {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxStatusCommandBody)
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading the request: " + err.Error()})
		return
	}
	if !s.StatusCommand.CheckToken(r.PostForm.Get("token")) {
		log.Printf("api: refused the status command from %s: wrong token", id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	answer := func(text string) {
		writeJSON(w, http.StatusOK, map[string]string{"response_type": "ephemeral", "text": text})
	}
	name, ok := s.Manifest.MattermostPresser(id.Name, r.PostForm.Get("user_id"))
	if !ok {
		log.Printf("api: refused the status command from %s for user %q: not a Mattermost server of the manifest, or a user it does not list", id.Name, r.PostForm.Get("user_id"))
		answer("You are not allowed to use this command.")
		return
	}
	text := s.StatusCommand.Run(r.Context(), r.PostForm.Get("text"), name)
	log.Printf("api: status command by %s: %s", name, text)
	answer(text)
}
