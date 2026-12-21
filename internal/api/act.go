// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"encoding/json"
	"errors"
	"html"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

// Actor checks and runs the action tokens of notification buttons (docs/notify.md, actions; docs/rollout/failover.md, M4d E4d).
type Actor interface {
	// Check checks a token for this host without using it (the confirmation page).
	Check(r *http.Request, token string) (notify.ActionToken, error)
	// Act checks a token, uses it and runs its operation; the answer says what was done. by is who pressed.
	Act(r *http.Request, token string, by string) (string, error)
}

const maxActBody = 8 << 10

// actCode is the status a refused token gets.
func actCode(err error) int {
	switch {
	case errors.Is(err, notify.ErrReplayToken):
		return http.StatusConflict
	case errors.Is(err, notify.ErrWrongTarget):
		return http.StatusMisdirectedRequest
	case errors.Is(err, notify.ErrInvalidToken), errors.Is(err, notify.ErrExpiredToken):
		return http.StatusBadRequest
	}
	return http.StatusUnprocessableEntity // the token was good; the operation refused it
}

// presser is who may press a button: one of the owner's devices (the phone that shows the ntfy button, the browser the confirmation link opens
// in). A host never presses one, and anything the identity check does not know is refused.
func (s *Server) presser(w http.ResponseWriter, r *http.Request) (Identity, bool) {
	id, ok := s.caller(w, r)
	if !ok {
		return id, false
	}
	if s.Act == nil || id.Kind != "device" {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return id, false
	}
	return id, true
}

// actConfirm handles GET /v1/act/confirm?token=...: the page a signed link opens. It names the operation and asks; opening it does nothing (links
// are prefetched), and it does not use the token.
func (s *Server) actConfirm(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.presser(w, r); !ok {
		return
	}
	tok := r.URL.Query().Get("token")
	t, err := s.Act.Check(r, tok)
	if err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(actCode(err))
		io.WriteString(w, "This button cannot be pressed: "+err.Error()+"\n")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, ConfirmPage(tok, t))
}

// actPost handles POST /v1/act: a button pressed. The token comes as JSON {"token": ...} (the ntfy button) or as the form field token (the
// confirmation page, which then gets a page back).
func (s *Server) actPost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.presser(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxActBody))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading the request: " + err.Error()})
		return
	}
	form := strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
	var tok string
	if form {
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if err := r.ParseForm(); err == nil {
			tok = r.PostForm.Get("token")
		}
	} else {
		var req struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(body, &req)
		tok = req.Token
	}
	if tok == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no token"})
		return
	}
	done, err := s.Act.Act(r, tok, id.Name)
	if err != nil {
		log.Printf("api: a press by %s refused: %v", id.Name, err)
		if form {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(actCode(err))
			io.WriteString(w, actPage("Not done", err.Error()))
			return
		}
		writeJSON(w, actCode(err), map[string]string{"error": err.Error()})
		return
	}
	log.Printf("api: %s pressed: %s", id.Name, done)
	if form {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, actPage("Done", done))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"done": done})
}

func actPage(title, text string) string {
	return "<!doctype html><html><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>" +
		html.EscapeString(title) + "</title>" + pageStyle + "</head><body><div><h2>" + html.EscapeString(title) + "</h2><p>" + html.EscapeString(text) + "</p></div></body></html>"
}

// maxMattermostBody bounds a Mattermost press: its context carries the post (title and text) besides the token.
const maxMattermostBody = 64 << 10

// mattermostPress is what the Mattermost server POSTs when a button is pressed: who pressed, and the context the button was posted with.
type mattermostPress struct {
	UserID  string            `json:"user_id"`
	Context map[string]string `json:"context"`
}

// actMattermost handles POST /v1/act/mattermost: a Mattermost button pressed (docs/notify.md, Mattermost). The Mattermost server makes the call, so the
// caller is the host it runs on, which the identity check knows as a host; it is let through only for a user the manifest lists for a Mattermost server on
// that host (manifest.Notifier.Users), and the token is checked and used like any other. Mattermost shows the answer: a refusal only to who pressed
// (ephemeral), a press done as the post replaced by one without its buttons that says who answered.
func (s *Server) actMattermost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.caller(w, r)
	if !ok {
		return
	}
	if s.Act == nil || id.Kind != "host" {
		log.Printf("api: refused %s for %s %q", r.URL.Path, id.Kind, id.Name)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return
	}
	var req mattermostPress
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMattermostBody)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading the request: " + err.Error()})
		return
	}
	name, ok := s.Manifest.MattermostPresser(id.Name, req.UserID)
	if !ok {
		log.Printf("api: refused a Mattermost press from %s by user %q: not a Mattermost server of the manifest, or a user it does not list", id.Name, req.UserID)
		writeJSON(w, http.StatusOK, map[string]string{"ephemeral_text": "You are not allowed to answer this."})
		return
	}
	done, err := s.Act.Act(r, req.Context["token"], name)
	if err != nil {
		log.Printf("api: a Mattermost press by %s refused: %v", name, err)
		writeJSON(w, http.StatusOK, map[string]string{"ephemeral_text": "Not done: " + err.Error()})
		return
	}
	log.Printf("api: %s pressed in Mattermost: %s", name, done)
	c := req.Context
	text := strings.TrimSpace(c["text"] + "\n\n**" + done + "** by " + name + " at " + time.Now().UTC().Format("15:04") + " UTC")
	writeJSON(w, http.StatusOK, map[string]any{
		"update": map[string]any{"message": "", "props": map[string]any{"attachments": []map[string]string{
			{"fallback": done, "color": c["color"], "title": c["title"], "text": text, "footer": c["footer"]},
		}}},
		"ephemeral_text": done,
	})
}
