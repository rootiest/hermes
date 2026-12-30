// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
)

// The message about an unclean stop names a notice the first watcher does not know and the second does.
func TestProviderNoticeNow(t *testing.T) {
	know := map[string]*tasks.NoticesState{"one": {}, "two": {Told: []tasks.ToldNotice{
		{Title: "Scheduled Maintenance - Ashburn", Link: "https://status.example/1", Hosts: []string{"atlas"}, At: time.Now(), Until: time.Now().Add(time.Hour)}}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, ok := know[strings.Split(r.URL.Path, "/")[1]]
		if !ok || !strings.HasSuffix(r.URL.Path, "/v1/provider-notices") {
			http.Error(w, "no", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(st)
	}))
	defer srv.Close()
	old := peerBase
	peerBase = func(h manifest.Host) string { return srv.URL + "/" + h.Nickname }
	defer func() { peerBase = old }()
	m := &manifest.Manifest{
		Hosts: map[string]manifest.Host{"zero": {Nickname: "down"}, "one": {Nickname: "one"}, "two": {Nickname: "two"},
			"atlas": {Provider: &manifest.HostProvider{Name: "rn"}}, "hestia": {}, "iolaus": {Provider: &manifest.HostProvider{Name: "rn"}}},
		ProviderNotices: &manifest.ProviderNotices{Hosts: []string{"zero", "one", "two"}, Providers: map[string]manifest.NoticeProvider{"rn": {Name: "RackNerd"}}},
	}
	if got := providerNoticeNow(m, "atlas"); !strings.Contains(got, "RackNerd has a maintenance notice out that can touch this server: Scheduled Maintenance - Ashburn\nhttps://status.example/1") {
		t.Errorf("atlas: %q", got)
	}
	for _, h := range []string{"hestia", "iolaus"} {
		if got := providerNoticeNow(m, h); got != "" {
			t.Errorf("%s: %q, want nothing", h, got)
		}
	}
}

func TestFetchFeed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ok" {
			http.Error(w, "challenge", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("<feed/>"))
	}))
	defer srv.Close()
	if b, err := fetchFeed(context.Background(), srv.Client(), srv.URL+"/ok"); err != nil || string(b) != "<feed/>" {
		t.Errorf("%q %v", b, err)
	}
	if _, err := fetchFeed(context.Background(), srv.Client(), srv.URL+"/no"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a refusal: %v", err)
	}
}
