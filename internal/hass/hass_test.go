// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hass_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/hass/hasstest"
)

func TestListAndIgnore(t *testing.T) {
	srv := hasstest.New("tok", hasstest.Issue{Domain: "hassio", IssueID: "unsupported_system_os", Active: true})
	defer srv.Close()
	s, err := hass.Connect(context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	issues, err := s.ListIssues()
	if err != nil || len(issues) != 1 || issues[0].Key() != "hassio/unsupported_system_os" || !issues[0].Active || issues[0].Ignored {
		t.Fatalf("issues = %+v, %v", issues, err)
	}
	if err := s.IgnoreIssue("hassio", "unsupported_system_os"); err != nil {
		t.Fatal(err)
	}
	if got := srv.Issues(); !got[0].Ignored {
		t.Fatalf("not ignored: %+v", got)
	}
	err = s.IgnoreIssue("hassio", "nope")
	var ce *hass.CommandError
	if !errors.As(err, &ce) || ce.Code != "not_found" || hass.Unreachable(err) {
		t.Fatalf("err = %v, want a refused command", err)
	}
}

// A row as Home Assistant 2026.12 sends it: no active flag (only active issues are listed), and ignored computed from dismissed_version.
func TestIssueWithoutActiveFlagIsActive(t *testing.T) {
	var is hass.Issue
	row := `{"issue_id":"unsupported_system_os","domain":"hassio","severity":"warning","translation_key":"unsupported_os","ignored":false,` +
		`"dismissed_version":null,"is_fixable":false,"breaks_in_ha_version":null,"created":"2026-12-18T13:34:14.407747+00:00","issue_domain":null}`
	if err := json.Unmarshal([]byte(row), &is); err != nil || !is.Active || is.Ignored || is.Key() != "hassio/unsupported_system_os" || is.Severity != "warning" {
		t.Fatalf("%+v %v", is, err)
	}
	if err := json.Unmarshal([]byte(`{"domain":"hassio","issue_id":"x","active":false}`), &is); err != nil || is.Active {
		t.Fatalf("an explicit active: false must hold: %+v %v", is, err)
	}
}

func TestRefusedToken(t *testing.T) {
	srv := hasstest.New("tok")
	defer srv.Close()
	_, err := hass.Connect(context.Background(), srv.URL, "wrong")
	if !errors.Is(err, hass.ErrAuth) || hass.Unreachable(err) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestUnreachable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	_, err = hass.Connect(context.Background(), "http://"+addr, "tok")
	if err == nil || !hass.Unreachable(err) {
		t.Fatalf("err = %v, want unreachable", err)
	}

	srv := hasstest.New("tok")
	defer srv.Close()
	srv.UnknownRepairs = true
	s, err := hass.Connect(context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.ListIssues(); !hass.Unreachable(err) {
		t.Fatalf("err = %v, want unknown_command counted as not ready", err)
	}
}

func TestReadToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(p, mode)
		return p
	}
	if tok, err := hass.ReadToken(write("ok", "abc.def\n", 0o600)); err != nil || tok != "abc.def" {
		t.Fatalf("got %q, %v", tok, err)
	}
	for name, c := range map[string]struct {
		body string
		mode os.FileMode
		want string
	}{
		"open":  {"abc\n", 0o644, "mode 0644"},
		"two":   {"abc\ndef\n", 0o600, "one line"},
		"empty": {"\n", 0o600, "one line"},
	} {
		if _, err := hass.ReadToken(write(name, c.body, c.mode)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	if _, err := hass.ReadToken(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing file read")
	}
}
