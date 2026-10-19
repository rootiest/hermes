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

	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

// Actor checks and runs the action tokens of notification buttons (docs/notify.md, actions; docs/m4.md, M4d E4d).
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
		html.EscapeString(title) + "</title></head><body><h2>" + html.EscapeString(title) + "</h2><p>" + html.EscapeString(text) + "</p></body></html>"
}
