// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const y = `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness}
services:
  status: {compose: docker/status, home: a, logo: rootiest-status, icons: {ok: icon-ok, bad: icon-bad}}
  gone:   {compose: docker/gone, home: a, logo: rootiest-removed}
  plain:  {compose: docker/plain, home: a, logo: none}
  unset:  {compose: docker/unset, home: a}
`

func man(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestUsesSkipsNoneAndIsSorted(t *testing.T) {
	got := Uses(man(t))
	want := []Use{
		{"gone", "logo", "rootiest-removed"},
		{"status", "bad", "icon-bad"},
		{"status", "logo", "rootiest-status"},
		{"status", "ok", "icon-ok"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("uses:\n got %v\nwant %v", got, want)
	}
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	color := filepath.Join(dir, "icons", "color")
	if err := os.MkdirAll(filepath.Join(color, "padded"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"rootiest-status.svg", "icon-ok.svg", "icon-bad.svg", "rootiest-lock.svg", "readme.txt"} {
		if err := os.WriteFile(filepath.Join(color, n), []byte("<svg/>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Check(man(t), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Missing) != 1 || res.Missing[0].Name != "rootiest-removed" || res.Missing[0].Service != "gone" {
		t.Errorf("missing: %+v", res.Missing)
	}
	if !reflect.DeepEqual(res.Unused, []string{"rootiest-lock"}) {
		t.Errorf("unused: %v", res.Unused)
	}
	if _, err := Check(man(t), filepath.Join(dir, "nope")); err == nil {
		t.Error("a directory that is not an icons checkout must be an error")
	}
}
