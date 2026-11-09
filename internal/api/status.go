// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

// StatusCommander carries out the Mattermost command that writes on the status page (docs/status-messages.md).
type StatusCommander interface {
	// CheckToken says whether the token Mattermost sent is the slash command's.
	CheckToken(token string) bool
	// Run carries out one line of the command for the named person and returns the answer.
	Run(ctx context.Context, line, by string) string
}

const (
	maxStatusCommandBody = 64 << 10
	// statusNotifyWait bounds a send for a device, shorter than the device waits. A send still going when it ends is queued here, so the device has its answer and does not ask
	// another host to send the same message.
	statusNotifyWait = 8 * time.Second
)

// statusNotify handles POST /v1/status/notify: one of the owner's devices, which holds no notifier credentials, asking this host to send what `hermes status post --notify yes`
// was given. POST /v1/notify stays for hosts. Two things must hold: the caller is a device of the manifest, and it carries the status page's token, the one thing a device
// needs to write there as well. Only the severity, title and body are taken, and the source is pinned to the device.
func (s *Server) statusNotify(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if s.Notify == nil || s.StatusToken == nil || id.Kind != "device" {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.StatusToken(token) {
		log.Printf("api: refused %s from %s: wrong token", r.URL.Path, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	if !s.notifyLimit.allow(id.Name, time.Now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many notifications from this device"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxNotifyBody))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading the request: " + err.Error()})
		return
	}
	var m notify.Message
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a notification: " + err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusNotifyWait)
	defer cancel()
	rc, err := s.Notify.Send(ctx, notify.Message{Source: pinSource(id.Name, "status"), Severity: m.Severity, Title: m.Title, Body: m.Body})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rc)
}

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
