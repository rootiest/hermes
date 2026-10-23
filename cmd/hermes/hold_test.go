// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestAHoldFileIsReadByTheDecidersChecks(t *testing.T) {
	dir := t.TempDir()
	old := holdPath
	holdPath = func(g string) string { return filepath.Join(dir, "failover-hold-"+g+".json") }
	defer func() { holdPath = old }()
	y := strings.Replace(shadowManifest, "cloudflare:", "  hestia: {tailnet: 100.64.0.9, role: standalone}\ncloudflare:", 1)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+"?"+r.URL.RawQuery)
		fmt.Fprint(w, `{"host": "hestia", "group": "a", "edge": "atlas", "serves": false, "status": "no answer"}`)
	}))
	defer srv.Close()
	oldBase := peerBase
	peerBase = func(manifest.Host) string { return srv.URL }
	defer func() { peerBase = oldBase }()
	p := probesFor(m, "a", "heracles", t.TempDir())
	if p.Held() {
		t.Error("no file, no hold")
	}
	os.WriteFile(holdPath("a"), []byte(`{"why": "moving disks", "at": "2026-10-23T12:00:00Z"}`), 0o644)
	if h, held := readHold("a"); !held || h.Why != "moving disks" || !p.Held() {
		t.Errorf("the hold: %+v %v", h, held)
	}
	os.WriteFile(holdPath("a"), []byte(`garbage`), 0o644)
	if _, held := readHold("a"); !held {
		t.Error("an unreadable hold file is a hold all the same")
	}
	ok, status, err := p.AskEdge(context.Background(), "hestia")
	if err != nil || ok || status != "no answer" || len(asked) != 1 || asked[0] != "/v1/edge?group=a" {
		t.Errorf("the edge question: %v %q %v %v", ok, status, err, asked)
	}
	if _, _, err := p.AskEdge(context.Background(), "iolaus"); err == nil {
		t.Error("an answer from another host is no opinion")
	}
}
