// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		code    int
		wantOut string
		wantErr string
	}{
		{"no arguments prints usage and fails", nil, 2, "", "Usage: hermes"},
		{"version", []string{"version"}, 0, "hermes dev", ""},
		{"version flag", []string{"--version"}, 0, "hermes dev", ""},
		{"help", []string{"help"}, 0, "Usage: hermes", ""},
		{"unknown command", []string{"frobnicate"}, 2, "", `unknown command "frobnicate"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if got := run(tc.args, &out, &errb); got != tc.code {
				t.Fatalf("exit code = %d, want %d", got, tc.code)
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("stdout %q does not contain %q", out.String(), tc.wantOut)
			}
			if !strings.Contains(errb.String(), tc.wantErr) {
				t.Errorf("stderr %q does not contain %q", errb.String(), tc.wantErr)
			}
		})
	}
}

func TestManifestCheck(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("version: 1\nhosts: {}\nservices: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		args    []string
		code    int
		wantOut string
		wantErr string
	}{
		{"example is ok", []string{"manifest", "check", "../../docs/examples/manifest.example.yaml"}, 0, "ok: 4 hosts, 4 services", ""},
		{"invalid manifest lists problems", []string{"manifest", "check", bad}, 1, "", "at least one host is required"},
		{"missing file", []string{"manifest", "check", "/nonexistent.yaml"}, 1, "", "no such file"},
		{"bad usage", []string{"manifest"}, 2, "", "usage: hermes manifest check"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if got := run(tc.args, &out, &errb); got != tc.code {
				t.Fatalf("exit code = %d, want %d (stderr %q)", got, tc.code, errb.String())
			}
			if !strings.Contains(out.String(), tc.wantOut) || !strings.Contains(errb.String(), tc.wantErr) {
				t.Errorf("stdout %q / stderr %q, want %q / %q", out.String(), errb.String(), tc.wantOut, tc.wantErr)
			}
		})
	}
}
