// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"flag"
	"io"
	"slices"
	"testing"
)

func TestStacksRel(t *testing.T) {
	root := "/home/rootiest/docker"
	cases := []struct{ in, want string }{
		{"memos", "memos"},
		{"memos/.env", "memos/.env"},
		{"./memos/../kutt/.env", "kutt/.env"},
		{"/home/rootiest/docker", "."},
		{"/home/rootiest/docker/memos/.env", "memos/.env"},
		{"/home/agents/docker/memos/.env", "memos/.env"},
		{"/home/agents/docker", "."},
		{"/home/agents/docker/", "."},
	}
	for _, c := range cases {
		if got, err := stacksRel(root, c.in); err != nil || got != c.want {
			t.Errorf("%s: got %q %v, want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"..", "../x", "memos/../../x", "/etc/passwd", "/home/rootiest/.config/hermes/host.key", "/home/agents/docker/../../rootiest/x", "/home/rootiest/dockerx/y"} {
		if got, err := stacksRel(root, bad); err == nil {
			t.Errorf("%s: accepted as %q", bad, got)
		}
	}
}

func TestParseInterspersed(t *testing.T) {
	for _, c := range []struct {
		args []string
		rest []string
		dry  bool
	}{
		{[]string{"pds", "--dry-run"}, []string{"pds"}, true},
		{[]string{"--dry-run", "pds", "memos/.env"}, []string{"pds", "memos/.env"}, true},
		{[]string{"pds", "memos"}, []string{"pds", "memos"}, false},
		{nil, nil, false},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		dry := fs.Bool("dry-run", false, "")
		rest, err := parseInterspersed(fs, c.args)
		if err != nil || !slices.Equal(rest, c.rest) || *dry != c.dry {
			t.Errorf("%v: got %v dry=%v %v", c.args, rest, *dry, err)
		}
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseInterspersed(fs, []string{"pds", "--bogus"}); err == nil {
		t.Error("an unknown flag after a path was accepted")
	}
}
