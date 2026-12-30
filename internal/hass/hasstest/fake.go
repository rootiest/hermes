// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package hasstest is a fake Home Assistant WebSocket API for tests: it signs in one token, answers repairs/list_issues from its list,
// repairs/ignore_issue by marking the issue ignored and the Bluetooth subscriptions from its Bluetooth and render_template with its Template, and records the commands it was sent.
package hasstest

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"git.rootiest.dev/rootiest/hermes/internal/wsframe"
)

// Issue is one Repairs entry of the fake. Active is the fake's own state: as Home Assistant does, repairs/list_issues lists only the active
// issues and sends no active flag.
type Issue struct {
	Domain   string `json:"domain"`
	IssueID  string `json:"issue_id"`
	Active   bool   `json:"-"`
	Ignored  bool   `json:"ignored"`
	Severity string `json:"severity"`
}

// Bluetooth is the fake's Bluetooth integration.
type Bluetooth struct {
	Modes     map[string]string // current scanning mode by scanner; empty for one that is not scanning
	Visible   []string          // addresses heard
	Gone      []string          // addresses that disappear right after
	Connected []string          // addresses connected through the first scanner
}

// Server is the fake. Set its fields before the first connection; read them through the methods afterwards.
type Server struct {
	*httptest.Server
	Token string
	// RefuseIgnore makes repairs/ignore_issue fail for these domain/issue_id keys.
	RefuseIgnore map[string]bool
	// UnknownRepairs answers every repairs command with unknown_command (Home Assistant still starting).
	UnknownRepairs bool
	// State is the core state get_config reports; empty is RUNNING.
	State string
	// Bluetooth is the fake's Bluetooth integration; nil when it is not set up.
	Bluetooth *Bluetooth
	// Template is the result of any template (render_template); TemplateError makes rendering fail instead.
	Template      any
	TemplateError string

	mu       sync.Mutex
	issues   []Issue
	commands []string
}

// New starts a fake that accepts token and holds issues.
func New(token string, issues ...Issue) *Server {
	s := &Server{Token: token, issues: issues, RefuseIgnore: map[string]bool{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Issues returns the fake's Repairs list as it stands.
func (s *Server) Issues() []Issue {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Issue(nil), s.issues...)
}

// SetIssues replaces the fake's Repairs list.
func (s *Server) SetIssues(issues ...Issue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues = issues
}

// Commands returns the commands the fake was sent, in order: the command type, and for ignore_issue its domain/issue_id.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

func frame(p []byte) []byte {
	hdr := []byte{0x81}
	if len(p) < 126 {
		hdr = append(hdr, byte(len(p)))
	} else {
		hdr = append(hdr, 126, byte(len(p)>>8), byte(len(p)))
	}
	return append(hdr, p...)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/websocket" || r.Header.Get("Upgrade") != "websocket" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = rw.Write(frame(b))
		_ = rw.Flush()
	}
	br := bufio.NewReader(rw)
	send(map[string]string{"type": "auth_required", "ha_version": "2026.12.0"})
	b, err := wsframe.ReadText(br, 1<<20)
	if err != nil {
		return
	}
	var auth struct {
		Type        string `json:"type"`
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(b, &auth) != nil || auth.Type != "auth" || auth.AccessToken != s.Token {
		send(map[string]string{"type": "auth_invalid", "message": "Invalid access token or password"})
		return
	}
	send(map[string]string{"type": "auth_ok", "ha_version": "2026.12.0"})
	for {
		b, err := wsframe.ReadText(br, 1<<20)
		if err != nil {
			return
		}
		var m struct {
			ID      int    `json:"id"`
			Type    string `json:"type"`
			Domain  string `json:"domain"`
			IssueID string `json:"issue_id"`
			Ignore  bool   `json:"ignore"`
		}
		if json.Unmarshal(b, &m) != nil {
			return
		}
		// An event for another subscription comes first, as Home Assistant may send one at any time.
		send(map[string]any{"id": m.ID + 1000, "type": "event", "event": map[string]any{}})
		fail := func(code, msg string) {
			send(map[string]any{"id": m.ID, "type": "result", "success": false, "error": map[string]string{"code": code, "message": msg}})
		}
		s.mu.Lock()
		rec := m.Type
		if m.Type == "repairs/ignore_issue" {
			rec += " " + m.Domain + "/" + m.IssueID
		}
		s.commands = append(s.commands, rec)
		s.mu.Unlock()
		switch {
		case m.Type == "ping":
			send(map[string]any{"id": m.ID, "type": "pong"})
		case m.Type == "get_config":
			state, comps := s.State, []string{"repairs"}
			if state == "" {
				state = "RUNNING"
			}
			if s.Bluetooth != nil {
				comps = append(comps, "bluetooth")
			}
			send(map[string]any{"id": m.ID, "type": "result", "success": true, "result": map[string]any{"state": state, "components": comps}})
		case strings.HasPrefix(m.Type, "bluetooth/subscribe_") && s.Bluetooth != nil:
			send(map[string]any{"id": m.ID, "type": "result", "success": true, "result": nil})
			event := func(v any) { send(map[string]any{"id": m.ID, "type": "event", "event": v}) }
			devices := func(addrs []string) []map[string]string {
				out := []map[string]string{}
				for _, a := range addrs {
					out = append(out, map[string]string{"address": a, "name": "a private name"})
				}
				return out
			}
			switch b := s.Bluetooth; strings.TrimPrefix(m.Type, "bluetooth/subscribe_") {
			case "scanner_state":
				for src, mode := range b.Modes {
					var cur any
					if mode != "" {
						cur = mode
					}
					event(map[string]any{"source": src, "adapter": "hci0", "current_mode": cur, "requested_mode": "auto"})
				}
			case "connection_allocations":
				if len(b.Modes) > 0 {
					event([]map[string]any{{"source": "hci0", "slots": 5, "free": 5 - len(b.Connected), "allocated": append([]string{}, b.Connected...)}})
				}
			case "advertisements":
				event(map[string]any{"add": devices(b.Visible)})
				for _, a := range b.Gone {
					event(map[string]any{"remove": devices([]string{a})})
				}
			}
		case m.Type == "render_template":
			send(map[string]any{"id": m.ID, "type": "result", "success": true, "result": nil})
			if s.TemplateError != "" {
				send(map[string]any{"id": m.ID, "type": "event", "event": map[string]any{"error": s.TemplateError, "level": "ERROR"}})
				continue
			}
			send(map[string]any{"id": m.ID, "type": "event", "event": map[string]any{"error": "a warning first", "level": "WARNING"}})
			send(map[string]any{"id": m.ID, "type": "event", "event": map[string]any{"result": s.Template, "listeners": map[string]any{}}})
		case s.UnknownRepairs:
			fail("unknown_command", "Unknown command.")
		case m.Type == "repairs/list_issues":
			s.mu.Lock()
			var issues []Issue
			for _, is := range s.issues {
				if is.Active {
					issues = append(issues, is)
				}
			}
			s.mu.Unlock()
			send(map[string]any{"id": m.ID, "type": "result", "success": true, "result": map[string]any{"issues": issues}})
		case m.Type == "repairs/ignore_issue":
			key := m.Domain + "/" + m.IssueID
			if s.RefuseIgnore[key] {
				fail("unknown_error", "refused by the fake")
				continue
			}
			found := false
			s.mu.Lock()
			for i := range s.issues {
				if s.issues[i].Domain == m.Domain && s.issues[i].IssueID == m.IssueID {
					s.issues[i].Ignored, found = m.Ignore, true
				}
			}
			s.mu.Unlock()
			if !found {
				fail("not_found", "Issue not found")
				continue
			}
			send(map[string]any{"id": m.ID, "type": "result", "success": true, "result": nil})
		default:
			fail("unknown_command", "Unknown command.")
		}
	}
}
