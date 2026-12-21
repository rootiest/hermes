// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// asHost is a caller named by a test header, as the tailnet would name it.
type byHeader struct{}

func (byHeader) Identify(r *http.Request) (api.Identity, bool) {
	return api.Identity{Name: r.Header.Get("X-Test-Host"), Kind: "host"}, r.Header.Get("X-Test-Host") != ""
}

func tempHolds(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	old := holdPath
	holdPath = func(g string) string { return filepath.Join(dir, "failover-hold-"+g+".json") }
	t.Cleanup(func() { holdPath = old })
}

func atPeer(t *testing.T, url string) {
	t.Helper()
	old := peerBase
	peerBase = func(manifest.Host) string { return url }
	t.Cleanup(func() { peerBase = old })
}

// Group C's deciders, heracles and atlas (docs/rollout/second-backup.md, "A hold on every decider"): a hold on heracles is sent to atlas, signed, and read back from it;
// the release removes it; a host that is no decider, or an unsigned request, is refused.
func TestAHoldIsSentToTheOtherDeciders(t *testing.T) {
	m, _ := tierRig(t)
	tempHolds(t)
	hk, err := hostkey.Generate(filepath.Join(t.TempDir(), "heracles.key"))
	if err != nil {
		t.Fatal(err)
	}
	pk, _ := hostkey.Generate(filepath.Join(t.TempDir(), "prometheus.key"))
	pub := func(k *hostkey.Key) []ed25519.PublicKey {
		p, _ := hostkey.ParsePublic(k.Public())
		return []ed25519.PublicKey{p}
	}
	keys := map[string][]ed25519.PublicKey{"heracles": pub(hk), "prometheus": pub(pk)}
	atlas := &api.Server{Self: "atlas", Manifest: m, Auth: byHeader{}, Holds: holdKeeper{m: m, self: "atlas"},
		Signed: &hostkey.Verifier{Self: "atlas", Keys: func(h string) []ed25519.PublicKey { return keys[h] }}}
	srv := httptest.NewServer(atlas.Handler())
	defer srv.Close()
	atPeer(t, srv.URL)
	as := func(host string, sign func(*http.Request, []byte, string) error) func(*http.Request, []byte, string) error {
		return func(r *http.Request, b []byte, target string) error {
			r.Header.Set("X-Test-Host", host)
			if sign == nil {
				return nil
			}
			return sign(r, b, target)
		}
	}
	ctx := context.Background()
	at := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	held := failover.HoldWord{Held: true, Why: "moving disks", At: at, By: "heracles"}

	if errs := pushHold(ctx, m, "c", "heracles", held, as("heracles", hostSigner(hk, "heracles"))); len(errs) != 1 || errs["atlas"] != nil {
		t.Fatalf("the hold sent to atlas: %v", errs)
	}
	if w := holdWord("c", "atlas"); w != held {
		t.Errorf("atlas's hold file: %+v", w)
	}
	client := &http.Client{Transport: headerTransport{"heracles"}}
	if heard := heardHolds(ctx, m, "c", "heracles", client); heard["atlas"] != held {
		t.Errorf("heracles hears atlas's hold: %+v", heard)
	}
	if errs := pushHold(ctx, m, "c", "heracles", failover.HoldWord{}, as("heracles", nil)); errs["atlas"] == nil {
		t.Error("an unsigned release is refused")
	}
	if errs := pushHold(ctx, m, "c", "heracles", failover.HoldWord{}, nil); errs["atlas"] == nil {
		t.Error("without a host key nothing is sent")
	}
	// prometheus is the home, no decider: refused, though signed
	if errs := pushHold(ctx, m, "c", "prometheus", failover.HoldWord{}, as("prometheus", hostSigner(pk, "prometheus"))); errs["atlas"] == nil || errs["heracles"] == nil {
		t.Errorf("a release from a host that is no decider is refused: %v", errs)
	}
	if _, isHeld := readHold("c"); !isHeld {
		t.Fatal("the refused releases left the hold")
	}
	if errs := pushHold(ctx, m, "c", "heracles", failover.HoldWord{}, as("heracles", hostSigner(hk, "heracles"))); errs["atlas"] != nil {
		t.Fatalf("the release: %v", errs)
	}
	if _, isHeld := readHold("c"); isHeld {
		t.Error("released, atlas's hold file is gone")
	}
	if heard := heardHolds(ctx, m, "c", "heracles", client); heard["atlas"].Held || len(heard) != 1 {
		t.Errorf("heracles hears atlas hold nothing: %+v", heard)
	}
	if err := (holdKeeper{m: m, self: "atlas"}).SetHold("c", "atlas", held); err == nil {
		t.Error("a host does not ask itself")
	}
}

type headerTransport struct{ host string }

// plainTransport is what headerTransport sends with, whatever a test makes http.DefaultTransport.
var plainTransport = http.DefaultTransport.(*http.Transport).Clone()

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Test-Host", h.host)
	return plainTransport.RoundTrip(r)
}

// Atlas's runner holds as it last heard heracles: it takes heracles's hold, keeps it while heracles is silent (lost with the home), drops it once
// heracles says it was released, and never drops its own.
func TestADeciderHoldsAsItLastHeardTheOthers(t *testing.T) {
	m, _ := tierRig(t)
	tempHolds(t)
	answer := api.HoldAnswer{Host: "heracles", Group: "c"}
	silent := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if silent || r.URL.Path != "/v1/failover/hold/c" {
			http.Error(w, "no", http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	atPeer(t, srv.URL)
	held := syncedHold(m, "c", "atlas")
	if held() {
		t.Error("no hold anywhere")
	}
	answer.HoldWord = failover.HoldWord{Held: true, Why: "moving disks", By: "heracles"}
	if !held() || holdWord("c", "atlas").By != "heracles" {
		t.Errorf("atlas takes heracles's hold: %+v", holdWord("c", "atlas"))
	}
	silent = true
	if !held() {
		t.Error("heracles silent: its hold, as last heard, stands")
	}
	silent, answer.HoldWord = false, failover.HoldWord{}
	if held() {
		t.Error("heracles released: atlas releases")
	}
	setHold("c", failover.HoldWord{Held: true, Why: "mine", By: "atlas"})
	if !held() || holdWord("c", "atlas").Why != "mine" {
		t.Error("atlas's own hold is a person's to release")
	}
	answer.Host = "iolaus"
	setHold("c", failover.HoldWord{})
	answer.HoldWord = failover.HoldWord{Held: true, Why: "x", By: "heracles"}
	if held() {
		t.Error("an answer for another host is no word of heracles")
	}
}

// A backup asks the home for its compose's hashed keys (docs/rollout/second-backup.md, "Compose drift"); a home that is not the service's answers nothing.
func TestTheHomeAnswersItsComposeHashes(t *testing.T) {
	m, _ := tierRig(t)
	prometheus := &api.Server{Self: "prometheus", Manifest: m, Auth: byHeader{},
		ComposeHashes: func(_ context.Context, s string) (map[string]string, error) {
			if s != "gitea" {
				return nil, nil
			}
			return map[string]string{"gitea.image": "ab"}, nil
		}}
	srv := httptest.NewServer(prometheus.Handler())
	defer srv.Close()
	atPeer(t, srv.URL)
	m.Services["other"] = manifest.Service{Compose: "docker/other", Home: "prometheus"}
	ask := homeCompose(m)
	ctx := context.Background()
	old := http.DefaultTransport
	http.DefaultTransport = headerTransport{"atlas"}
	defer func() { http.DefaultTransport = old }()
	if h, err := ask(ctx, "gitea"); err != nil || h["gitea.image"] != "ab" {
		t.Errorf("gitea: %v %v", h, err)
	}
	if h, err := ask(ctx, "other"); err != nil || h != nil {
		t.Errorf("nothing to give: %v %v", h, err)
	}
}
