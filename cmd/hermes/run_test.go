// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeTailscaleSocket serves a fixed tailscaled whois JSON response on a Unix socket in a temporary directory.
func fakeTailscaleSocket(t *testing.T, whoisJSON string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "t.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(whoisJSON))
	}))
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return sock
}

const daemonManifest = `
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: witness}
`

func TestRunDaemonServesAndStops(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	mf := filepath.Join(dir, "m.yaml")
	if err := os.WriteFile(mf, []byte(daemonManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	// Docker is unreachable here, so no scan succeeds: the API must still come up and say so.
	go func() {
		done <- runDaemon(ctx, runOptions{manifest: mf, host: "alpha", docker: filepath.Join(dir, "none.sock"), listen: "127.0.0.1:0", interval: time.Hour}, ready)
	}()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not start listening")
	}
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("healthz = %d, want 503 while no scan has succeeded", resp.StatusCode)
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
}

func TestRunDaemonRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	os.WriteFile(bad, []byte("version: 1\nhosts: {}\n"), 0o600)
	good := filepath.Join(dir, "good.yaml")
	os.WriteFile(good, []byte(daemonManifest), 0o600)
	for name, o := range map[string]runOptions{
		"missing manifest":  {manifest: filepath.Join(dir, "none.yaml")},
		"invalid manifest":  {manifest: bad},
		"unknown host":      {manifest: good, host: "zz"},
		"host not detected": {manifest: good}, // no interface has the example address
	} {
		if err := runDaemon(context.Background(), o, nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestRunDaemonSchedulesTasksAndServesThem(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	mf := filepath.Join(dir, "m.yaml")
	y := `
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: witness, maintenance: {selftest: {mode: on, schedule: "every 1h"}}}
access: {tag: tag:hermes, owner: me@example.com}
`
	tsSock := fakeTailscaleSocket(t, `{"Node":{"Name":"me.tailnet.ts.net.","ComputedName":"me"},"UserProfile":{"LoginName":"me@example.com"}}`)
	if err := os.WriteFile(mf, []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- runDaemon(ctx, runOptions{manifest: mf, host: "alpha", docker: filepath.Join(dir, "none.sock"), listen: "127.0.0.1:0", tsSocket: tsSock, interval: time.Hour}, ready)
	}()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not start listening")
	}
	resp, err := http.Get("http://" + addr + "/v1/tasks")
	if err != nil {
		t.Fatal(err)
	}
	var ov struct {
		KillSwitch bool `json:"kill_switch"`
		Tasks      []struct {
			Name, Mode, Effective, Schedule string
			Next                            *time.Time
		} `json:"tasks"`
	}
	err = json.NewDecoder(resp.Body).Decode(&ov)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || len(ov.Tasks) != 1 {
		t.Fatalf("/v1/tasks: %d %v %+v", resp.StatusCode, err, ov)
	}
	if tk := ov.Tasks[0]; tk.Name != "selftest" || tk.Mode != "on" || tk.Effective != "on" || tk.Next == nil {
		t.Errorf("the scheduler has a next run for it: %+v", tk)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "hermes", "state.db")); err != nil {
		t.Errorf("the state database is created in the data directory: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon must stop, scheduler included")
	}
}

func TestRunDaemonWatchesJobsAndServesThem(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	art := filepath.Join(home, "report.json")
	if err := os.WriteFile(art, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	mf := filepath.Join(dir, "m.yaml")
	y := `
version: 1
hosts:
  alpha:
    tailnet: 100.64.0.1
    role: witness
    jobs:
      caddy-sync: {max_age: 15m}
      restic: {max_age: 7h, artifact: report.json}
      lost: {max_age: 1h, artifact: not-there.json}
access: {tag: tag:hermes, owner: me@example.com}
`
	tsSock := fakeTailscaleSocket(t, `{"Node":{"Name":"me.tailnet.ts.net.","ComputedName":"me"},"UserProfile":{"LoginName":"me@example.com"}}`)
	if err := os.WriteFile(mf, []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- runDaemon(ctx, runOptions{manifest: mf, host: "alpha", docker: filepath.Join(dir, "none.sock"), listen: "127.0.0.1:0", tsSocket: tsSock, interval: time.Hour}, ready)
	}()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not start listening")
	}
	resp, err := http.Get("http://" + addr + "/v1/tasks")
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Tasks []any `json:"tasks"`
		Jobs  []struct {
			Name, State, Problem string
		} `json:"jobs"`
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || len(out.Jobs) != 3 || len(out.Tasks) != 0 {
		t.Fatalf("/v1/tasks: %d %v %+v", resp.StatusCode, err, out)
	}
	got := map[string]string{}
	for _, j := range out.Jobs {
		got[j.Name] = j.State
	}
	if got["caddy-sync"] != "waiting" || got["restic"] != "ok" || got["lost"] != "stale" {
		t.Errorf("a wrapped job not yet run is waiting, a fresh artifact is ok, a missing one is stale: %v", got)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon must stop")
	}
}

func TestAStateDatabaseThatLostItsFilesEndsTheDaemonAndTellsTheOwner(t *testing.T) {
	var title, body string
	var ended error
	onStateLost([]string{"state.db-shm", "state.db-wal"}, "heracles", func(ti, b string) { title, body = ti, b }, func(err error) { ended = err })
	if !errors.Is(ended, errStateLost) {
		t.Errorf("the daemon ends with the cause: %v", ended)
	}
	if !strings.Contains(title, "heracles") || !strings.Contains(body, "state.db-shm, state.db-wal") || !strings.Contains(body, "restarting") {
		t.Errorf("the notice names the host and the files: %q %q", title, body)
	}
	// the cause comes back out of a cancelled context as the daemon's error, a plain cancel does not
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errStateLost)
	if !errors.Is(context.Cause(ctx), errStateLost) {
		t.Error("cause")
	}
}

// The whole path: a daemon whose state database loses its WAL (deleted under it, as on Heracles on 2026-10-23) notices, ends with the cause and
// closes cleanly, so that the unit restarts it.
func TestRunDaemonEndsWhenItsStateDatabaseLosesItsFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	old := stateWatchEvery
	stateWatchEvery = 50 * time.Millisecond
	defer func() { stateWatchEvery = old }()
	mf := filepath.Join(dir, "m.yaml")
	if err := os.WriteFile(mf, []byte(daemonManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- runDaemon(context.Background(), runOptions{manifest: mf, host: "alpha", docker: filepath.Join(dir, "none.sock"), listen: "127.0.0.1:0", interval: time.Hour}, ready)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not start listening")
	}
	select {
	case err := <-done:
		t.Fatalf("a healthy daemon ended: %v", err)
	case <-time.After(300 * time.Millisecond): // several looks, nothing lost
	}
	wal := defaultStatePath() + "-wal"
	if _, err := os.Stat(wal); err != nil {
		t.Skipf("the daemon holds no state database here: %v", err)
	}
	if err := os.Remove(wal); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errStateLost) {
			t.Errorf("it should end with the cause: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not notice its WAL was gone")
	}
}
