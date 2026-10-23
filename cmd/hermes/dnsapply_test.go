// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/edgedns"
)

// statefulCloudflare is one zone whose records can be listed, made, changed and deleted.
type statefulCloudflare struct {
	mu   sync.Mutex
	recs map[string]edgedns.Record
	next int
}

func (f *statefulCloudflare) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		reply := func(v any) { json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
		var body edgedns.Record
		json.NewDecoder(r.Body).Decode(&body)
		id := strings.TrimPrefix(r.URL.Path, "/zones/z1/dns_records/")
		switch {
		case r.URL.Path == "/zones":
			reply([]map[string]string{{"id": "z1", "name": "example.dev"}})
		case r.URL.Path == "/zones/z1/load_balancers":
			reply([]any{})
		case r.URL.Path == "/zones/z1/dns_records" && r.Method == http.MethodGet:
			var out []edgedns.Record
			for _, rec := range f.recs {
				out = append(out, rec)
			}
			sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
			reply(out)
		case r.URL.Path == "/zones/z1/dns_records" && r.Method == http.MethodPost:
			f.next++
			body.ID = fmt.Sprintf("n%d", f.next)
			f.recs[body.ID] = body
			reply(body)
		case r.Method == http.MethodPatch:
			rec := f.recs[id]
			rec.Content, rec.TTL, rec.Proxied = body.Content, body.TTL, body.Proxied
			f.recs[id] = rec
			reply(rec)
		case r.Method == http.MethodDelete:
			delete(f.recs, id)
			reply(map[string]string{"id": id})
		default:
			http.NotFound(w, r)
		}
	}))
}

func (f *statefulCloudflare) dump() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.recs {
		out = append(out, fmt.Sprintf("%s %s %s ttl %d", r.Name, r.Type, r.Content, r.TTL))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func TestApplyRepointsCreatesRefusesMovesAndRestores(t *testing.T) {
	dir := t.TempDir()
	mp := filepath.Join(dir, "manifest.yaml")
	y := strings.Replace(liveManifest, "names: [example.dev]", "names: [example.dev, new.example.dev, far.example.dev]", 1)
	os.WriteFile(mp, []byte(y), 0o644)
	cf := &statefulCloudflare{recs: map[string]edgedns.Record{
		"r1": {ID: "r1", Type: "A", Name: "old.example.dev", Content: "127.0.0.1", TTL: 300},
		"r2": {ID: "r2", Type: "CNAME", Name: "example.dev", Content: "old.example.dev", TTL: 1},
		"r3": {ID: "r3", Type: "CNAME", Name: "far.example.dev", Content: "other.example.dev", TTL: 1},
		"r4": {ID: "r4", Type: "A", Name: "other.example.dev", Content: "192.0.2.2", TTL: 1},
	}}
	srv := cf.server()
	defer srv.Close()
	oldBase, oldDir := dnsAPIBase, dnsJournalDir
	dnsAPIBase, dnsJournalDir = srv.URL, func() string { return filepath.Join(dir, "journals") }
	defer func() { dnsAPIBase, dnsJournalDir = oldBase, oldDir }()
	t.Setenv("HERMES_CF_DNS_TOKEN", "tok")
	before := cf.dump()
	apply := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"dns", "apply", "--manifest", mp, "--state", filepath.Join(dir, "none.db")}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}

	// far.example.dev is answered from 192.0.2.2 now; live is made at atlas (127.0.0.1): that moves it
	code, out := apply()
	if code != 0 || !strings.Contains(out, "192.0.2.2 -> 127.0.0.1  MOVES") || !strings.Contains(out, "Dry run") || cf.dump() != before {
		t.Fatalf("dry run: %d\n%s", code, out)
	}
	if code, out = apply("--yes"); code != 1 || cf.dump() != before {
		t.Fatalf("a move without --allow-moves is refused: %d\n%s", code, out)
	}

	// only the names that do not move
	if code, out = apply("--yes", "--only", "live.example.dev,example.dev,new.example.dev"); code != 0 || !strings.Contains(out, "3 changes made") {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	want := strings.Join([]string{
		"example.dev CNAME live.example.dev ttl 1",
		"far.example.dev CNAME other.example.dev ttl 1",
		"live.example.dev A 127.0.0.1 ttl 60",
		"new.example.dev CNAME live.example.dev ttl 1",
		"old.example.dev A 127.0.0.1 ttl 300",
		"other.example.dev A 192.0.2.2 ttl 1",
	}, "\n")
	if cf.dump() != want {
		t.Fatalf("records:\n%s\nwant:\n%s", cf.dump(), want)
	}
	journals, _ := filepath.Glob(filepath.Join(dir, "journals", "apply-*.json"))
	if len(journals) != 1 {
		t.Fatalf("journals: %v", journals)
	}
	if code, out = apply("--restore", journals[0]); code != 0 || !strings.Contains(out, "3 changes would be undone") || cf.dump() != want {
		t.Fatalf("a restore without --yes: %d\n%s", code, out)
	}
	if code, out = apply("--restore", journals[0], "--yes"); code != 0 || cf.dump() != before {
		t.Fatalf("restore: %d\n%s\nrecords:\n%s", code, out, cf.dump())
	}
}
