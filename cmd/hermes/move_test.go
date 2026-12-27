// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type rewriteTransport struct {
	matchHost string
	target    http.RoundTripper
	targetURL string
}

func (rt rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	if strings.HasPrefix(clone.URL.Host, rt.matchHost) {
		u := strings.TrimPrefix(rt.targetURL, "http://")
		clone.URL.Host = u
	}
	return rt.target.RoundTrip(clone)
}

func moveTestRig(t *testing.T) (*manifest.Manifest, string, *state.DB, *hostkey.Key) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	k, err := hostkey.Generate(defaultHostKey())
	if err != nil {
		t.Fatal(err)
	}
	y := strings.ReplaceAll(signedReadsManifest, "SWITCH", "true")
	y = strings.ReplaceAll(y, "KEY", k.Public())
	m, err := manifest.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	was := standbyDocker // no copy runs here: never this machine's own Docker
	standbyDocker = func() dockeract.API { return fakeContainers{} }
	t.Cleanup(func() { standbyDocker = was })
	if err := os.MkdirAll(filepath.Join(home, "docker/svc"), 0o755); err != nil {
		t.Fatal(err)
	}
	return m, home, db, k
}

func sqliteFixtureBytes(t *testing.T) []byte {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fixture.db")
	db, err := state.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLastCopyFetchesAndInstallsTheFinalGeneration(t *testing.T) {
	m, home, db, k := moveTestRig(t)
	payload := sqliteFixtureBytes(t)
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	var nowCalled atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/replica/svc/now":
			if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get(hostkey.Header), "host=h2;") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			nowCalled.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/v1/replica/svc":
			idx := replicate.Index{
				Service: "svc",
				Gen:     "gen-final",
				TakenAt: time.Now().UTC(),
				Snapshots: []replicate.Snapshot{
					{Name: "s.db", SHA256: hexSum, Bytes: int64(len(payload))},
				},
			}
			_ = json.NewEncoder(w).Encode(idx)
		case "/v1/replica/svc/gen-final/s.db":
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oldBase, oldTr := peerBase, http.DefaultTransport
	peerBase = func(manifest.Host) string { return srv.URL }
	http.DefaultTransport = rewriteTransport{matchHost: "100.64.0.1:", target: srv.Client().Transport, targetURL: srv.URL}
	defer func() { peerBase, http.DefaultTransport = oldBase, oldTr }()

	if err := lastCopy(m, "g", "h2", home, db, hostSigner(k, "h2"))(context.Background(), "svc"); err != nil {
		t.Fatalf("lastCopy: %v", err)
	}
	if nowCalled.Load() != 1 {
		t.Errorf("expected /now called once, got %d", nowCalled.Load())
	}
	installed, err := os.ReadFile(filepath.Join(home, "docker/svc/s.db"))
	if err != nil {
		t.Fatalf("installed file missing: %v", err)
	}
	if string(installed) != string(payload) {
		t.Errorf("installed bytes mismatch: got %d bytes, want %d", len(installed), len(payload))
	}
}

func TestLastCopyFailsWhenOwnerDoesNotAnswer(t *testing.T) {
	m, home, db, k := moveTestRig(t)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()

	oldBase := peerBase
	peerBase = func(manifest.Host) string { return srv.URL }
	defer func() { peerBase = oldBase }()

	err := lastCopy(m, "g", "h2", home, db, hostSigner(k, "h2"))(context.Background(), "svc")
	if err == nil || !strings.Contains(err.Error(), "asking h1 for its last copy of svc") {
		t.Errorf("expected connection error mentioning h1 and svc, got: %v", err)
	}
}

func TestLastCopyFailsWhenCheckFails(t *testing.T) {
	m, home, db, k := moveTestRig(t)
	payload := sqliteFixtureBytes(t)
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	standbyPath := filepath.Join(home, "docker/svc/s.db")
	if err := os.WriteFile(standbyPath, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/replica/svc/now":
			if mode == "now-500" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("busy"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/v1/replica/svc":
			taken := time.Now().UTC()
			if mode == "stale-gen" {
				taken = taken.Add(-time.Hour)
			}
			idx := replicate.Index{
				Service: "svc",
				Gen:     "gen-1",
				TakenAt: taken,
				Snapshots: []replicate.Snapshot{
					{Name: "s.db", SHA256: hexSum, Bytes: int64(len(payload))},
				},
			}
			_ = json.NewEncoder(w).Encode(idx)
		case "/v1/replica/svc/gen-1/s.db":
			if mode == "bad-hash" {
				_, _ = w.Write([]byte("corrupt-bytes"))
				return
			}
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oldBase, oldTr := peerBase, http.DefaultTransport
	peerBase = func(manifest.Host) string { return srv.URL }
	http.DefaultTransport = rewriteTransport{matchHost: "100.64.0.1:", target: srv.Client().Transport, targetURL: srv.URL}
	defer func() { peerBase, http.DefaultTransport = oldBase, oldTr }()

	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "now-500", want: "500 Internal Server Error"},
		{name: "stale-gen", want: "not the last copy"},
		{name: "bad-hash", want: "fetching s.db"},
	} {
		mode = tc.name
		err := lastCopy(m, "g", "h2", home, db, hostSigner(k, "h2"))(context.Background(), "svc")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want substring %q", tc.name, err, tc.want)
		}
		got, _ := os.ReadFile(standbyPath)
		if string(got) != "keep-me" {
			t.Errorf("%s: standby file was modified: %q", tc.name, string(got))
		}
	}
}

func TestStaleMarkerAllowsOrRefusesAMove(t *testing.T) {
	m, home, db, _ := moveTestRig(t)
	ctx := context.Background()
	marker := absUnder(home, m.GroupMarker("g"))

	// No marker on disk: allowed.
	if why := staleMarker(ctx, m, "g", home, db); why != "" {
		t.Fatalf("no marker: got %q, want empty", why)
	}

	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("2026-10-26T00:00:00Z\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Marker present with no plans: refused.
	if why := staleMarker(ctx, m, "g", home, db); !strings.Contains(why, marker) || !strings.Contains(why, "group g's promoted marker") {
		t.Errorf("marker with no plans: got %q", why)
	}

	// Running promote plan does not allow a move.
	if err := db.CreatePlan(ctx, state.Plan{ID: "p-prom", Group: "g", Kind: failback.KindPromote, Steps: []string{"s"}, Created: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	if why := staleMarker(ctx, m, "g", home, db); why == "" {
		t.Error("marker with running promote: expected refusal")
	}
	_ = db.UpdatePlan(ctx, "p-prom", 1, state.PlanDone, "", time.Unix(2, 0))

	// Running move plan: allowed to resume.
	if err := db.CreatePlan(ctx, state.Plan{ID: "p-move-run", Group: "g", Kind: failback.KindMove, Steps: []string{"s"}, Created: time.Unix(3, 0)}); err != nil {
		t.Fatal(err)
	}
	if why := staleMarker(ctx, m, "g", home, db); why != "" {
		t.Errorf("marker with running move: got %q, want empty", why)
	}

	// Failed move plan as the latest plan: allowed to resume.
	if err := db.UpdatePlan(ctx, "p-move-run", 0, state.PlanFailed, "boom", time.Unix(4, 0)); err != nil {
		t.Fatal(err)
	}
	if why := staleMarker(ctx, m, "g", home, db); why != "" {
		t.Errorf("marker with failed move: got %q, want empty", why)
	}

	// Done move plan as the latest plan: refused.
	if err := db.UpdatePlan(ctx, "p-move-run", 1, state.PlanDone, "", time.Unix(5, 0)); err != nil {
		t.Fatal(err)
	}
	if why := staleMarker(ctx, m, "g", home, db); why == "" {
		t.Error("marker with done move: expected refusal")
	}
}
