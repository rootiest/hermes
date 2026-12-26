// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// parseProblemLine matches rootiest-hub's parseProblem: "kind name reason...".
func parseProblemLine(line string) (kind, name, reason string) {
	f := strings.SplitN(line, " ", 3)
	switch len(f) {
	case 1:
		return "item", f[0], "failing"
	case 2:
		return f[0], f[1], "failing"
	}
	return f[0], f[1], f[2]
}

func TestDaemonHealthRegistry(t *testing.T) {
	var nilHealth *daemonHealth
	nilHealth.Set("k", "failover a", "not deciding", errors.New("x"), 0)
	if got := nilHealth.Problems(context.Background()); got != nil {
		t.Fatalf("nil health: %v", got)
	}

	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := newDaemonHealth()
	h.now = func() time.Time { return now }

	// Configuration errors show at once, with whitespace and line breaks collapsed.
	h.Set("cfg", "notifications reload", "failed", errors.New("line 1\n\tline 2\r\n  line 3"), 0)
	got := h.Problems(context.Background())
	if len(got) != 1 || got[0] != "notifications reload failed: line 1 line 2 line 3" {
		t.Fatalf("config error: %v", got)
	}
	h.Set("cfg", "", "", nil, 0)
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("cleared: %v", got)
	}

	// Network errors wait for networkProblemDelay (10 min), keep their start time and identity across repeats, and clear when fixed.
	h.Set("net", "dns live.example.dev", "cannot be judged", errors.New("dial timeout"), networkProblemDelay)
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("before 10m: %v", got)
	}
	now = now.Add(9 * time.Minute)
	h.Set("net", "dns live.example.dev", "cannot be judged", errors.New("502\nBad Gateway"), networkProblemDelay)
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("at 9m: %v", got)
	}
	now = now.Add(time.Minute)
	got = h.Problems(context.Background())
	if len(got) != 1 || got[0] != "dns live.example.dev cannot be judged for 10 min: 502 Bad Gateway" {
		t.Fatalf("at 10m: %v", got)
	}
	kind1, name1, _ := parseProblemLine(got[0])
	now = now.Add(110 * time.Minute)
	h.Set("net", "dns live.example.dev", "cannot be judged", errors.New("403 Forbidden"), networkProblemDelay)
	got = h.Problems(context.Background())
	if len(got) != 1 || got[0] != "dns live.example.dev cannot be judged for 2 h: 403 Forbidden" {
		t.Fatalf("at 2h: %v", got)
	}
	kind2, name2, _ := parseProblemLine(got[0])
	if kind1 != "dns" || name1 != "live.example.dev" || kind1 != kind2 || name1 != name2 {
		t.Fatalf("identity changed: (%q,%q) -> (%q,%q)", kind1, name1, kind2, name2)
	}
	h.Set("net", "", "", nil, 0)
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("cleared network error: %v", got)
	}
}

func TestStartLiveReportsMissingPrereqsToHealth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := manifest.Parse(strings.NewReader(`version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: docker/standby/PROMOTED}
cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}
failover_groups:
  a: {home: atlas, backups: [heracles], check: {url: "https://git.example.dev/", pool: f15a7c0dc359306842f7b06d06e9638c}}
  b: {home: atlas, backups: [heracles], check: {url: "https://hub.example.dev/", pool: 11111111111111111111111111111111}}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  hub: {compose: docker/hub, home: atlas, fallbacks: [heracles], failover: b}
`))
	if err != nil {
		t.Fatal(err)
	}

	h := newDaemonHealth()
	closeFn := startLive(context.Background(), m, "heracles", home, nil, nil, h)
	closeFn()
	got := h.Problems(context.Background())
	if len(got) != 2 || !strings.HasPrefix(got[0], "failover a not deciding: ") || !strings.HasPrefix(got[1], "failover b not deciding: ") {
		t.Fatalf("missing notifier and lender for multiple groups: %v", got)
	}

	h = newDaemonHealth()
	closeFn = startLive(context.Background(), m, "heracles", home, &notify.Engine{}, &replicate.Lender{}, h)
	closeFn()
	got = h.Problems(context.Background())
	if len(got) != 2 || !strings.HasPrefix(got[0], "failover a not deciding: no host key") || !strings.HasPrefix(got[1], "failover b not deciding: no host key") {
		t.Fatalf("missing host key: %v", got)
	}
}

func TestStartEdgeLiveStateErrorReportsEachTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Make state.db's parent path a regular file so state.Open fails.
	if err := os.MkdirAll(filepath.Join(home, ".local", "share"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".local", "share", "hermes"), []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(strings.NewReader(`version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, edge: true}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, edge: true}
  prometheus: {tailnet: 100.64.0.3, public: 192.0.2.3, role: worker}
dns:
  targets:
    - {name: live.example.dev, hosts: [atlas, heracles], decider: prometheus, check: "https://pages.example.dev/"}
    - {name: live2.example.dev, hosts: [atlas, heracles], decider: prometheus, check: "https://pages.example.dev/"}
  default: live.example.dev
  names: [example.dev]
`))
	if err != nil {
		t.Fatal(err)
	}
	h := newDaemonHealth()
	closeFn := startEdgeLive(context.Background(), m, "prometheus", home, nil, h)
	closeFn()
	got := h.Problems(context.Background())
	if len(got) != 2 || !strings.HasPrefix(got[0], "dns live.example.dev not deciding: ") || !strings.HasPrefix(got[1], "dns live2.example.dev not deciding: ") {
		t.Fatalf("expected one line per target: %v", got)
	}
}

func TestEdgeLiveDeciderHealthConfigAndNetworkErrors(t *testing.T) {
	m := liveTestManifest(t, "dry-run")
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := newDaemonHealth()
	h.now = func() time.Time { return now }

	var cfErr bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfErr {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
			return
		}
		if r.URL.Path == "/zones" {
			_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"z1","name":"example.dev"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"r1","type":"A","name":"live.example.dev","content":"127.0.0.1","ttl":60}]}`))
	}))
	defer srv.Close()

	var tokErr error
	d := &edgeLiveDecider{
		m: m, t: m.DNS.Targets[0], mode: manifest.ModeDryRun, base: srv.URL, db: db, health: h,
		token: func() (string, error) { return "tok", tokErr },
		look: func(context.Context) map[string]edgeView {
			return map[string]edgeView{"atlas": {Serves: true}, "heracles": {Serves: true}}
		},
		logf: func(string, ...any) {},
		now:  func() time.Time { return now },
	}
	step := func() {
		err := d.check(context.Background())
		delay := networkProblemDelay
		var cfgErr edgeConfigError
		if err == nil || errors.As(err, &cfgErr) {
			delay = 0
		}
		h.Set(edgeLiveKey(d.t.Name), "dns "+d.t.Name, "cannot be judged", err, delay)
	}

	// Token file error shows at once, and disappears when fixed.
	tokErr = os.ErrNotExist
	step()
	if got := h.Problems(context.Background()); len(got) != 1 || !strings.HasPrefix(got[0], "dns live.example.dev cannot be judged: ") {
		t.Fatalf("token error at once: %v", got)
	}
	tokErr = nil
	step()
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("recovered from token error: %v", got)
	}

	// Network/API error waits 10 minutes and clears when recovered.
	cfErr = true
	step()
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("transient network error must not show at once: %v", got)
	}
	now = now.Add(10 * time.Minute)
	step()
	if got := h.Problems(context.Background()); len(got) != 1 || !strings.HasPrefix(got[0], "dns live.example.dev cannot be judged for 10 min: ") {
		t.Fatalf("persistent network error after 10m: %v", got)
	}
	cfErr = false
	step()
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("recovered from network error: %v", got)
	}
}

func TestWatchReloadWithHealthReportsAndClearsWithoutSending(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newDaemonHealth()
	hup := make(chan os.Signal, 2)
	done := make(chan struct{})
	var fail bool
	go func() {
		watchReloadWithHealth(ctx, hup, func() (string, error) {
			if fail {
				return "", errors.New("mode 0644")
			}
			return "1 secret", nil
		}, h)
		close(done)
	}()

	fail = true
	hup <- os.Interrupt
	deadline := time.Now().Add(time.Second)
	for len(h.Problems(context.Background())) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.Problems(context.Background()); len(got) != 1 || got[0] != "notifications reload failed: mode 0644" {
		t.Fatalf("reload error: %v", got)
	}

	fail = false
	hup <- os.Interrupt
	deadline = time.Now().Add(time.Second)
	for len(h.Problems(context.Background())) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("cleared after reload succeeds: %v", got)
	}
	cancel()
	<-done
}

func TestLiveDeciderHealthReportsAndClears(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := newDaemonHealth()
	takeover := failover.TakeoverPath(t.TempDir(), "a")
	if err := os.WriteFile(takeover, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &failover.Live{
		Group:  "a",
		File:   takeover,
		DB:     db,
		Health: func(err error) { h.Set("live:a", "failover a", "cannot be judged", err, liveErrorDelay(err)) },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		l.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(time.Second)
	for len(h.Problems(context.Background())) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := h.Problems(context.Background()); len(got) != 1 || !strings.HasPrefix(got[0], "failover a cannot be judged: ") {
		t.Fatalf("live error in /problems: %v", got)
	}
	l.Health(nil)
	if got := h.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("cleared: %v", got)
	}
}

func TestRegistryLinesHaveDistinctStableIdentity(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := newDaemonHealth()
	h.now = func() time.Time { return now }

	// Populate one entry of every distinct problem in the registry, with multiline errors.
	h.Set("notify-reload", "notifications reload", "failed", errors.New("bad yaml\nline 4"), 0)
	h.Set("live:a", "failover a", "not deciding", errors.New("no notifications"), 0)
	h.Set("live:b", "failover b", "cannot be judged", errors.New("first error\ndetail"), networkProblemDelay)
	h.Set("dns:live.example.dev", "dns live.example.dev", "not deciding", errors.New("db\nlocked"), 0)
	h.Set("dns:live2.example.dev", "dns live2.example.dev", "cannot be judged", errors.New("timeout"), networkProblemDelay)

	now = now.Add(10 * time.Minute)
	lines1 := h.Problems(context.Background())

	// Also include the startNotify failure line.
	r := newNotifyRig(t)
	m, err := manifest.Load(r.manifest)
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Join(r.home, ".config/hermes/notify-secrets.yaml"), 0o644)
	_, startNotifyProblems, _ := startNotify(t.Context(), m, "h1", r.home)
	lines1 = append(lines1, startNotifyProblems(t.Context())...)

	if len(lines1) != 6 {
		t.Fatalf("expected 6 distinct lines, got %d: %v", len(lines1), lines1)
	}

	reservedKinds := map[string]bool{
		"container": true, "unit": true, "runner": true, "filesystem": true,
		"report": true, "docker": true, "task": true, "standby": true, "notify:": true,
	}
	seen1 := map[string]string{}
	for _, l := range lines1 {
		if strings.ContainsAny(l, "\n\r") {
			t.Fatalf("line break in problem line: %q", l)
		}
		k, n, reason := parseProblemLine(l)
		if reservedKinds[k] || reason == "" {
			t.Fatalf("bad kind/reason in %q: kind=%q name=%q reason=%q", l, k, n, reason)
		}
		id := k + " " + n
		if prev, dup := seen1[id]; dup {
			t.Fatalf("duplicate identity %q for %q and %q", id, prev, l)
		}
		seen1[id] = l
	}

	// Change every error message and advance elapsed time: every (kind, name) must remain identical.
	now = now.Add(2 * time.Hour)
	h.Set("notify-reload", "notifications reload", "failed", errors.New("different error"), 0)
	h.Set("live:a", "failover a", "cannot be judged", errors.New("different error"), 0)
	h.Set("live:b", "failover b", "cannot be judged", errors.New("different error"), networkProblemDelay)
	h.Set("dns:live.example.dev", "dns live.example.dev", "cannot be judged", errors.New("different error"), 0)
	h.Set("dns:live2.example.dev", "dns live2.example.dev", "cannot be judged", errors.New("different error"), networkProblemDelay)

	lines2 := append(h.Problems(context.Background()), startNotifyProblems(t.Context())...)
	seen2 := map[string]bool{}
	for _, l := range lines2 {
		if strings.ContainsAny(l, "\n\r") {
			t.Fatalf("line break in problem line: %q", l)
		}
		k, n, _ := parseProblemLine(l)
		id := k + " " + n
		if _, ok := seen1[id]; !ok {
			t.Fatalf("identity %q was not stable across time/error change (%q)", id, l)
		}
		seen2[id] = true
	}
	if len(seen2) != len(seen1) {
		t.Fatalf("identity count changed: %d vs %d", len(seen2), len(seen1))
	}
}
