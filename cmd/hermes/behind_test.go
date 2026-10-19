// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
)

func peer(name, version string, signed *time.Time, stale bool) api.HostEntry {
	return api.HostEntry{Name: name, Stale: stale, View: &catalog.View{Snapshot: &catalog.Snapshot{Host: catalog.HostFacts{Hermes: version, ManifestSigned: signed}}}}
}

func TestAHostLeftBehindSaysSoAfterTheGrace(t *testing.T) {
	t0 := time.Date(2026, 10, 19, 16, 0, 0, 0, time.UTC)
	old, newer, newest := t0.Add(-2*time.Hour), t0.Add(-10*time.Minute), t0.Add(-5*time.Minute)
	now := t0
	fleet := []api.HostEntry{
		peer("hestia", "aaa", &old, false),   // this host
		peer("atlas", "ccc", &newest, false), // the newest comes first by name: it must not be replaced by an older one
		peer("heracles", "bbb", &newer, false),
		peer("iolaus", "zzz", &[]time.Time{t0}[0], true), // stale: not believed
		peer("prometheus", "", nil, false),               // unsigned
	}
	b := &behindWatch{self: "hestia", version: "aaa", signed: old, collect: func(context.Context) []api.HostEntry { return fleet }, now: func() time.Time { return now }}
	b.check(context.Background())
	if len(b.Problems(context.Background())) != 0 {
		t.Error("within the grace: a deploy under way")
	}
	now = now.Add(behindGrace)
	b.check(context.Background())
	p := b.Problems(context.Background())
	if len(p) != 1 || !strings.Contains(p[0], "atlas runs ccc") || !strings.Contains(p[0], "since 2026-10-19 16:00 UTC") ||
		!strings.Contains(p[0], "it runs aaa with the manifest signed 2026-10-19 14:00 UTC") || !strings.Contains(p[0], "make deploy HOSTS=hestia") {
		t.Errorf("the newest peer, and how to fix it: %v", p)
	}
	// deployed: the line goes at once
	b.signed = newest
	b.check(context.Background())
	if len(b.Problems(context.Background())) != 0 {
		t.Error("caught up")
	}
	// behind again later: the grace starts over
	b.signed = old
	b.check(context.Background())
	if len(b.Problems(context.Background())) != 0 {
		t.Error("a new grace")
	}
}

func TestAhead(t *testing.T) {
	t0 := time.Date(2026, 10, 19, 16, 0, 0, 0, time.UTC)
	later := t0.Add(time.Minute)
	if p, _, _ := ahead("a", t0, []api.HostEntry{peer("a", "x", &t0, false), peer("b", "x", &t0, false)}); p != "" {
		t.Errorf("the same deploy: %s", p)
	}
	if p, _, _ := ahead("a", t0, []api.HostEntry{peer("b", "y", &later, true), {Name: "c"}}); p != "" {
		t.Errorf("a stale or empty view: %s", p)
	}
	if p, v, at := ahead("a", time.Time{}, []api.HostEntry{peer("b", "y", &later, false)}); p != "b" || v != "y" || !at.Equal(later) {
		t.Errorf("an unsigned host is behind any signed one: %s %s %v", p, v, at)
	}
}

func TestManifestSignedAt(t *testing.T) {
	dir := t.TempDir()
	m := filepath.Join(dir, "manifest.yaml")
	if !manifestSignedAt(m).IsZero() {
		t.Error("no signature")
	}
	os.WriteFile(m+".sig", []byte("not a signature"), 0o600)
	if !manifestSignedAt(m).IsZero() {
		t.Error("an unreadable one")
	}
	src, err := filepath.Glob("../../internal/trust/testdata/fido2/*.sig")
	if err != nil || len(src) == 0 {
		t.Skip("no signature fixture")
	}
	b, _ := os.ReadFile(src[0])
	os.WriteFile(m+".sig", b, 0o600)
	if manifestSignedAt(m).IsZero() {
		t.Error("a signature's time")
	}
}
