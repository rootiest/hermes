// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hass_test

import (
	"context"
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
