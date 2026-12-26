// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const haosManifest = `
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: witness}
  talos: {tailnet: 100.64.0.9, role: standalone, platform: haos, heartbeat_port: 8098}
`

func TestAHAOSHostServesTheHeartbeatPagesAndNoAPI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	mf := filepath.Join(dir, "m.yaml")
	if err := os.WriteFile(mf, []byte(haosManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	bootRig(t)
	alive := filepath.Join(dir, ".local", "share", "hermes", "alive.json") // there while it runs, so an unclean stop is noticed (docs/heartbeat.md)
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	// no Docker socket is given at all: a Home Assistant OS host has none
	go func() {
		done <- runDaemon(ctx, runOptions{manifest: mf, host: "talos", docker: filepath.Join(dir, "none.sock"), listen: "127.0.0.1:0", interval: time.Hour}, ready)
	}()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not start listening")
	}
	get := func(path string) (int, string) {
		t.Helper()
		var code int
		var body string
		// the first scan runs as the daemon starts; give it a moment
		for range 50 {
			resp, err := http.Get("http://" + addr + path)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			code, body = resp.StatusCode, string(b)
			if code != http.StatusServiceUnavailable {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		return code, body
	}
	if code, body := get("/vitals"); code != http.StatusOK || !strings.HasPrefix(body, "beat ") {
		t.Errorf("/vitals = %d %q, want 200 and a beat line", code, body)
	}
	if code, body := get("/problems"); code != http.StatusOK || strings.TrimSpace(body) != "" {
		t.Errorf("/problems = %d %q, want 200 and nothing wrong (no containers to miss)", code, body)
	}
	if code, body := get("/healthz"); code != http.StatusOK || !strings.Contains(body, `"ok": true`) || !strings.Contains(body, `"host": "talos"`) || !strings.Contains(body, `"manifest": "`) {
		t.Errorf("/healthz = %d %q, want ok with the host and the manifest in use", code, body)
	}
	if code, _ := get("/v1/fleet"); code != http.StatusNotFound {
		t.Errorf("/v1/fleet = %d, want 404: the API is not served", code)
	}
	if code, _ := get("/net.json"); code != http.StatusNotFound {
		t.Errorf("/net.json = %d, want 404 without a netprobe block", code)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(alive); err == nil {
			break
		} else if time.Now().After(end) {
			t.Errorf("the alive file while Hermes runs: %v", err)
			break
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not stop")
	}
	if _, err := os.Stat(alive); !os.IsNotExist(err) {
		t.Errorf("a stopped Hermes leaves the alive file: %v", err)
	}
}

func TestAHAOSHostNeedsAHeartbeatPort(t *testing.T) {
	dir := t.TempDir()
	mf := filepath.Join(dir, "m.yaml")
	os.WriteFile(mf, []byte(strings.Replace(haosManifest, ", heartbeat_port: 8098", "", 1)), 0o600)
	err := runDaemon(context.Background(), runOptions{manifest: mf, host: "talos", interval: time.Hour}, nil)
	if err == nil || !strings.Contains(err.Error(), "heartbeat_port") {
		t.Errorf("err = %v, want one about heartbeat_port", err)
	}
}
