// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const liveManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, edge: true}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, edge: true}
  prometheus: {tailnet: 100.64.0.3, public: 192.0.2.3, role: worker}
  hestia: {tailnet: 100.64.0.9, role: standalone}
dns:
  targets:
    - {name: live.example.dev, hosts: [atlas, heracles], decider: prometheus, check: "https://pages.example.dev/"}
  default: live.example.dev
  names: [example.dev]
`

func liveTestManifest(t *testing.T, mode string) *manifest.Manifest {
	t.Helper()
	y := liveManifest
	if mode != "" {
		y = strings.Replace(y, `check: "https://pages.example.dev/"}`, `check: "https://pages.example.dev/", mode: `+mode+`}`, 1)
	}
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestOnlyTheDecidersLiveTargetsAreWatched(t *testing.T) {
	if got := liveTargets(liveTestManifest(t, ""), "prometheus"); len(got) != 1 || got[0].LiveMode() != manifest.ModeDryRun {
		t.Errorf("prometheus: %+v", got)
	}
	if got := liveTargets(liveTestManifest(t, ""), "atlas"); len(got) != 0 {
		t.Errorf("atlas decides nothing: %+v", got)
	}
	if got := liveTargets(liveTestManifest(t, "off"), "prometheus"); len(got) != 0 {
		t.Errorf("off: %+v", got)
	}
}

func TestAWitnessThatSeesTheEdgeServeIsEnough(t *testing.T) {
	m := liveTestManifest(t, "")
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("host"))
		fmt.Fprintf(w, `{"host": "hestia", "target": %q, "edge": %q, "serves": true, "status": "200 OK"}`, q.Get("target"), q.Get("host"))
	}))
	defer srv.Close()
	old := peerBase
	peerBase = func(h manifest.Host) string {
		if h.Tailnet == "100.64.0.9" {
			return srv.URL
		}
		return "http://127.0.0.1:1" // heracles is a target's host, never a witness; nothing else answers
	}
	defer func() { peerBase = old }()
	t1 := m.DNS.Targets[0]
	t1.Hosts = []string{"atlas"} // 127.0.0.1:443 refuses at once (nothing listens there in a test): prometheus sees no answer, so it asks
	h := m.Hosts["atlas"]
	h.Public = "127.0.0.1"
	m.Hosts["atlas"] = h
	views := edgeLook(m, t1, "prometheus")(context.Background())
	v := views["atlas"]
	// heracles is a witness here (no longer one of the target's hosts), and does not answer
	if !v.Serves || strings.Join(asked, ",") != "atlas" || len(v.Views) != 3 || !strings.HasPrefix(v.Views[0], "prometheus: no answer") ||
		!strings.HasPrefix(v.Views[1], "heracles: no opinion") || v.Views[2] != "hestia: 200 OK (serves)" {
		t.Fatalf("%+v asked %v", v, asked)
	}
}

// fakeLiveCloudflare holds one A record, and counts the writes.
type fakeLiveCloudflare struct {
	content string
	writes  []string
}

func (f *fakeLiveCloudflare) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(v any) { json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
		switch {
		case r.URL.Path == "/zones":
			reply([]map[string]string{{"id": "z1", "name": "example.dev"}})
		case r.URL.Path == "/zones/z1/dns_records" && r.Method == http.MethodGet:
			reply([]map[string]any{{"id": "r1", "type": "A", "name": "live.example.dev", "content": f.content, "ttl": 60}})
		case r.URL.Path == "/zones/z1/dns_records/r1" && r.Method == http.MethodPatch:
			var b struct {
				Content string
				TTL     int
			}
			json.NewDecoder(r.Body).Decode(&b)
			f.writes = append(f.writes, fmt.Sprintf("%s ttl %d", b.Content, b.TTL))
			f.content = b.Content
			reply(map[string]string{})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestTheLiveDeciderMovesOnlyInModeOn(t *testing.T) {
	for _, mode := range []string{"dry-run", "on"} {
		t.Run(mode, func(t *testing.T) {
			m := liveTestManifest(t, mode)
			cf := &fakeLiveCloudflare{content: "192.0.2.1"} // atlas
			srv := cf.server()
			defer srv.Close()
			db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
			atlasUp := true
			var sent []string
			d := &edgeLiveDecider{m: m, t: m.DNS.Targets[0], mode: m.DNS.Targets[0].LiveMode(), base: srv.URL, db: db,
				token: func() (string, error) { return "tok", nil },
				look: func(context.Context) map[string]edgeView {
					return map[string]edgeView{"atlas": {Serves: atlasUp, Views: []string{"prometheus: x"}}, "heracles": {Serves: true}}
				},
				send: func(title, body string) { sent = append(sent, title) },
				logf: func(string, ...any) {}, now: func() time.Time { return now }}
			step := func(n int) {
				for range n {
					if err := d.check(context.Background()); err != nil {
						t.Fatal(err)
					}
					now = now.Add(30 * time.Second)
				}
			}
			step(2)
			atlasUp = false
			step(6) // 2.5 min down: it decides to leave at 2 min
			evs, _ := db.FailoverEvents(context.Background(), edgeLiveKey("live.example.dev"), time.Time{}, 0)
			var kinds []string
			for _, e := range evs {
				kinds = append(kinds, e.Kind+": "+e.Detail)
			}
			all := strings.Join(kinds, "\n")
			if mode == "dry-run" {
				if len(cf.writes) != 0 || len(sent) != 0 || strings.Count(all, "would point at heracles (dry run)") != 1 {
					t.Fatalf("writes %v sent %v events:\n%s", cf.writes, sent, all)
				}
				return
			}
			if strings.Join(cf.writes, ",") != "192.0.2.2 ttl 60" || len(sent) != 1 || sent[0] != "live.example.dev now points at heracles" ||
				!strings.Contains(all, "pointed at heracles") {
				t.Fatalf("writes %v sent %v events:\n%s", cf.writes, sent, all)
			}
			atlasUp = true
			step(19) // 9.5 min up: not yet
			if len(cf.writes) != 1 {
				t.Fatalf("came back early: %v", cf.writes)
			}
			step(2)
			if strings.Join(cf.writes, ",") != "192.0.2.2 ttl 60,192.0.2.1 ttl 60" || len(sent) != 2 {
				t.Fatalf("did not come back after 10 min: %v %v", cf.writes, sent)
			}
		})
	}
}
