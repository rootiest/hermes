// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package hass is a small client for Home Assistant's WebSocket API (/api/websocket): it signs in with a long-lived access token and sends the
// few commands Hermes needs (the Repairs list and ignoring an issue, the Bluetooth integration's state, the labelled devices). It is for short exchanges: connect, send a command or two, close.
package hass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/wsframe"
)

// messageLimit bounds one message from Home Assistant (a Repairs list is a few kB).
const messageLimit = 4 << 20

// DefaultTimeout bounds one connection when the caller's context has no earlier deadline.
const DefaultTimeout = 30 * time.Second

// ErrAuth is returned when Home Assistant refuses the token.
var ErrAuth = errors.New("home assistant refused the access token")

// CommandError is Home Assistant's answer to a command it refused.
type CommandError struct {
	Command string
	Code    string
	Message string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("%s refused: %s (%s)", e.Command, e.Message, e.Code)
}

// Unreachable says whether err means Home Assistant could not be asked at all (down, restarting, still starting), rather than that it said no.
// A refused token and a refused command are not unreachable; neither is a command Home Assistant does not know yet: while it starts, the Repairs
// integration may not be loaded, so unknown_command is counted as not ready.
func Unreachable(err error) bool {
	if err == nil || errors.Is(err, ErrAuth) {
		return false
	}
	var ce *CommandError
	if errors.As(err, &ce) {
		return ce.Code == "unknown_command"
	}
	return true
}

// ReadToken reads a long-lived access token from a file that only its owner may read (mode 0600 or stricter) and that holds one line.
func ReadToken(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s: not a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s: mode %04o lets others read the token (want 0600)", path, st.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", fmt.Errorf("%s: must hold the token alone on one line", path)
	}
	return tok, nil
}

// Session is a signed-in connection.
type Session struct {
	conn *wsframe.Conn
	id   int
	// events, when set, collects the events of this session's own commands, by command id (Bluetooth, render)
	events map[int][]json.RawMessage
}

// Connect opens base's /api/websocket (base is Home Assistant's http or https URL, without a path) and signs in with token. The whole session,
// commands included, must finish by ctx's deadline, or within DefaultTimeout when that is sooner.
func Connect(ctx context.Context, base, token string) (*Session, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	u.Path = "/api/websocket"
	return connect(ctx, u, token)
}

// connect opens a session on the WebSocket API at u.
func connect(ctx context.Context, u *url.URL, token string) (*Session, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	conn, err := wsframe.Dial(ctx, u)
	if err != nil {
		return nil, err
	}
	s := &Session{conn: conn}
	if err := s.auth(token); err != nil {
		conn.Close()
		return nil, err
	}
	return s, nil
}

// Close ends the session.
func (s *Session) Close() error { return s.conn.Close() }

func (s *Session) read() (map[string]json.RawMessage, error) {
	b, err := wsframe.ReadText(s.conn.R, messageLimit)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("home assistant sent something that is not JSON: %w", err)
	}
	return m, nil
}

func str(m map[string]json.RawMessage, k string) string {
	var s string
	_ = json.Unmarshal(m[k], &s)
	return s
}

func (s *Session) auth(token string) error {
	m, err := s.read()
	if err != nil {
		return err
	}
	if t := str(m, "type"); t != "auth_required" {
		return fmt.Errorf("home assistant greeted with %q, not auth_required", t)
	}
	b, _ := json.Marshal(map[string]string{"type": "auth", "access_token": token})
	if err := wsframe.WriteText(s.conn, b); err != nil {
		return err
	}
	if m, err = s.read(); err != nil {
		return err
	}
	switch t := str(m, "type"); t {
	case "auth_ok":
		return nil
	case "auth_invalid":
		return ErrAuth
	default:
		return fmt.Errorf("home assistant answered the sign-in with %q", t)
	}
}

// call sends one command and returns its result, skipping anything else Home Assistant sends meanwhile.
func (s *Session) call(cmd string, fields map[string]any) (json.RawMessage, error) {
	s.id++
	msg := map[string]any{"id": s.id, "type": cmd}
	for k, v := range fields {
		msg[k] = v
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if err := wsframe.WriteText(s.conn, b); err != nil {
		return nil, err
	}
	for {
		m, err := s.read()
		if err != nil {
			return nil, err
		}
		var id int
		if json.Unmarshal(m["id"], &id) != nil {
			continue
		}
		t := str(m, "type")
		if t == "event" && s.events != nil {
			s.events[id] = append(s.events[id], m["event"])
		}
		if id == s.id && t == "pong" {
			return nil, nil
		}
		if id != s.id || t != "result" {
			continue
		}
		var ok bool
		_ = json.Unmarshal(m["success"], &ok)
		if !ok {
			var e struct{ Code, Message string }
			_ = json.Unmarshal(m["error"], &e)
			return nil, &CommandError{Command: cmd, Code: e.Code, Message: e.Message}
		}
		return m["result"], nil
	}
}

// Issue is one entry of the Repairs list. Home Assistant lists only active issues and leaves the active flag out of each row, so Active is true
// unless a row says otherwise.
type Issue struct {
	Domain   string `json:"domain"`
	IssueID  string `json:"issue_id"`
	Active   bool   `json:"-"`
	Ignored  bool   `json:"ignored"`
	Severity string `json:"severity"`
}

// UnmarshalJSON reads a row, taking a missing active flag as true.
func (i *Issue) UnmarshalJSON(b []byte) error {
	type row Issue
	var r struct {
		row
		Active *bool `json:"active"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*i = Issue(r.row)
	i.Active = r.Active == nil || *r.Active
	return nil
}

// Key is the issue's domain/issue_id.
func (i Issue) Key() string { return i.Domain + "/" + i.IssueID }

// ListIssues returns the Repairs list (repairs/list_issues).
func (s *Session) ListIssues() ([]Issue, error) {
	raw, err := s.call("repairs/list_issues", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		Issues []Issue `json:"issues"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("repairs/list_issues: %w", err)
	}
	return r.Issues, nil
}

// IgnoreIssue marks one issue ignored (repairs/ignore_issue with ignore: true).
func (s *Session) IgnoreIssue(domain, issueID string) error {
	_, err := s.call("repairs/ignore_issue", map[string]any{"domain": domain, "issue_id": issueID, "ignore": true})
	return err
}

// withTimeout gives ctx the default deadline when it has none sooner.
func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < DefaultTimeout {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, DefaultTimeout)
}
