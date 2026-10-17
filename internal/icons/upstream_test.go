// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var bg = context.Background()

// fakeUpstream is a stand-in for pages.rootiest.fyi and Gitea. files maps a path under icons/ to its bytes; commits maps it to the commits that touched it,
// newest first.
type fakeUpstream struct {
	mu          sync.Mutex
	files       map[string]string
	commits     map[string][]apiCommit
	pagesDown   bool
	apiDown     bool
	lastUntil   string
	lastRef     string
	lastPath    string
	rawAt       map[string]string // "sha:path" -> bytes
	pagesPaths  []string
	commitCalls int
}

func (f *fakeUpstream) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/icons/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.pagesPaths = append(f.pagesPaths, r.URL.EscapedPath())
		if f.pagesDown {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		b, ok := f.files[strings.TrimPrefix(r.URL.Path, "/icons/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(b))
	})
	mux.HandleFunc("/api/commits", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.commitCalls++
		if f.apiDown {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		f.lastUntil, f.lastPath = r.URL.Query().Get("until"), r.URL.Query().Get("path")
		list := []apiCommit{}
		for _, c := range f.commits[strings.TrimPrefix(f.lastPath, "icons/")] {
			if u, err := time.Parse(time.RFC3339, f.lastUntil); f.lastUntil != "" && err == nil && c.Commit.Committer.Date.After(u) {
				continue // newer than the moment asked about
			}
			list = append(list, c)
		}
		json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("/api/raw/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.lastRef = r.URL.Query().Get("ref")
		b, ok := f.rawAt[f.lastRef+":"+strings.TrimPrefix(r.URL.Path, "/api/raw/icons/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(b))
	})
	return mux
}

func newFake(t *testing.T) (*fakeUpstream, *Fetcher) {
	t.Helper()
	f := &fakeUpstream{files: map[string]string{}, commits: map[string][]apiCommit{}, rawAt: map[string]string{}}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, &Fetcher{PagesURL: srv.URL + "/icons/", APIURL: srv.URL + "/api/"}
}

func commit(sha, msg string, date time.Time) apiCommit {
	var c apiCommit
	c.SHA, c.Commit.Message, c.Commit.Committer.Date = sha, msg, date
	return c
}

func TestHashAndItsFailures(t *testing.T) {
	f, fetch := newFake(t)
	f.files["color/raster/rootiest-notes/rootiest-notes#256px.webp"] = "webp-bytes" // a # would start a fragment: the path must be escaped
	got, err := fetch.Hash(bg, "color/raster/rootiest-notes/rootiest-notes#256px.webp")
	if err != nil || got != Sum([]byte("webp-bytes")) {
		t.Fatalf("hash: %q %v", got, err)
	}
	if len(f.pagesPaths) != 1 || !strings.Contains(f.pagesPaths[0], "rootiest-notes%23256px.webp") {
		t.Errorf("the path is escaped segment by segment: %v", f.pagesPaths)
	}
	if _, err := fetch.Hash(bg, "color/nope.svg"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a 404 is ErrNotFound: %v", err)
	}
	f.pagesDown = true
	if _, err := fetch.Hash(bg, "color/nope.svg"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a 502 is an error but not 'not found': %v", err)
	}
	f.pagesDown = false
	f.files["color/huge.png"] = strings.Repeat("x", MaxFileBytes+1)
	if _, err := fetch.Hash(bg, "color/huge.png"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("an oversized file is refused: %v", err)
	}
	f.files["color/limit.png"] = strings.Repeat("x", MaxFileBytes)
	if _, err := fetch.Hash(bg, "color/limit.png"); err != nil {
		t.Errorf("exactly the limit is fine: %v", err)
	}
}

func TestCommits(t *testing.T) {
	f, fetch := newFake(t)
	d1, d2, d3 := time.Date(2026, 10, 14, 1, 0, 0, 0, time.UTC), time.Date(2026, 10, 15, 2, 0, 0, 0, time.UTC), time.Date(2026, 10, 16, 3, 0, 0, 0, time.FixedZone("x", -4*3600))
	// The server may ignore limit=1: the first of several is the newest.
	f.commits["color/a.svg"] = []apiCommit{commit("c3", "feat: third\n\nbody", d3), commit("c2", "second", d2), commit("c1", "first", d1)}
	c, err := fetch.LastCommit(bg, "color/a.svg")
	if err != nil || c.SHA != "c3" || c.Message != "feat: third" || !c.Date.Equal(d3) || c.Date.Location() != time.UTC {
		t.Fatalf("last commit: %+v %v", c, err)
	}
	if f.lastPath != "icons/color/a.svg" || f.lastUntil != "" {
		t.Errorf("asked for %q until %q", f.lastPath, f.lastUntil)
	}
	if _, err := fetch.LastCommit(bg, "color/untouched.svg"); !errors.Is(err, ErrNotFound) {
		t.Errorf("no commit touched it: %v", err)
	}
	at := time.Date(2026, 10, 16, 23, 59, 59, 0, time.UTC)
	if _, err := fetch.CommitAt(bg, "color/a.svg", at); err != nil {
		t.Fatal(err)
	}
	if f.lastUntil != "2026-10-16T23:59:59Z" {
		t.Errorf("until: %q", f.lastUntil)
	}
	f.apiDown = true
	if _, err := fetch.LastCommit(bg, "color/a.svg"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a 500 is an error but not 'not found': %v", err)
	}
}

func TestHashAt(t *testing.T) {
	f, fetch := newFake(t)
	f.rawAt["c2:color/a b.svg"] = "old bytes"
	got, err := fetch.HashAt(bg, "color/a b.svg", "c2")
	if err != nil || got != Sum([]byte("old bytes")) || f.lastRef != "c2" {
		t.Fatalf("hash at: %q %v (ref %q)", got, err, f.lastRef)
	}
	if _, err := fetch.HashAt(bg, "color/a b.svg", "c9"); !errors.Is(err, ErrNotFound) {
		t.Errorf("not there at that commit: %v", err)
	}
}

func newTracker(t *testing.T, fetch *Fetcher, sources ...string) (*Tracker, *state.DB, *time.Time) {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	return &Tracker{State: db, Fetcher: fetch, Sources: func() []string { return sources }, Now: func() time.Time { return now }}, db, &now
}

func TestRefreshKeepsTheCacheWhenUpstreamCannotBeReached(t *testing.T) {
	f, fetch := newFake(t)
	d := time.Date(2026, 10, 14, 1, 0, 0, 0, time.UTC)
	f.files["color/a.svg"], f.commits["color/a.svg"] = "v1", []apiCommit{commit("c1", "feat: a", d)}
	tr, db, now := newTracker(t, fetch, "color/a.svg")

	tr.Refresh(bg)
	u, _ := db.Upstream(bg, "color/a.svg")
	if u == nil || u.SHA256 != Sum([]byte("v1")) || u.Commit != "c1" || u.CommitMsg != "feat: a" || !u.CommitDate.Equal(d) || !u.FetchedAt.Equal(*now) {
		t.Fatalf("first fetch: %+v", u)
	}
	if errs, ran := tr.Errors(); len(errs) != 0 || !ran.Equal(*now) {
		t.Errorf("no errors after a good run: %v %v", errs, ran)
	}

	// pages.rootiest.fyi is down: the cache is untouched, and the error is remembered.
	*now = now.Add(time.Hour)
	f.pagesDown = true
	tr.Refresh(bg)
	if got, _ := db.Upstream(bg, "color/a.svg"); got.SHA256 != u.SHA256 || !got.FetchedAt.Equal(u.FetchedAt) || !got.MissingSince.IsZero() {
		t.Errorf("a failed fetch changes nothing: %+v", got)
	}
	if errs, _ := tr.Errors(); errs["color/a.svg"] == nil {
		t.Errorf("the failure is remembered: %v", errs)
	}

	// Back up, the file changed but Gitea is down: the new hash is kept, the old commit is NOT claimed for it.
	f.pagesDown, f.apiDown = false, true
	f.files["color/a.svg"] = "v2"
	tr.Refresh(bg)
	got, _ := db.Upstream(bg, "color/a.svg")
	if got.SHA256 != Sum([]byte("v2")) || got.Commit != "" {
		t.Errorf("changed file, no commit info: %+v", got)
	}
	// Gitea still down and the file has not changed since: whatever commit we know is kept.
	db.SetUpstream(bg, state.Upstream{Source: "color/a.svg", SHA256: Sum([]byte("v2")), Commit: "c2", CommitDate: d, CommitMsg: "m", FetchedAt: *now})
	tr.Refresh(bg)
	if got, _ := db.Upstream(bg, "color/a.svg"); got.Commit != "c2" || got.CommitMsg != "m" {
		t.Errorf("unchanged file keeps its commit: %+v", got)
	}
}

func TestRefreshMarksOnlyAClearNotFoundAsMissing(t *testing.T) {
	f, fetch := newFake(t)
	f.files["color/a.svg"] = "v1"
	tr, db, now := newTracker(t, fetch, "color/a.svg", "color/gone.svg")
	tr.Refresh(bg)
	if u, _ := db.Upstream(bg, "color/gone.svg"); u == nil || u.MissingSince.IsZero() {
		t.Errorf("a 404 marks it missing: %+v", u)
	}
	if u, _ := db.Upstream(bg, "color/a.svg"); u == nil || !u.MissingSince.IsZero() {
		t.Errorf("a present file is not missing: %+v", u)
	}
	// It comes back.
	*now = now.Add(time.Hour)
	f.files["color/gone.svg"] = "back"
	tr.Refresh(bg)
	if u, _ := db.Upstream(bg, "color/gone.svg"); !u.MissingSince.IsZero() || u.SHA256 != Sum([]byte("back")) {
		t.Errorf("found again: %+v", u)
	}
	// A server error is not "missing".
	f.pagesDown = true
	tr.Refresh(bg)
	if u, _ := db.Upstream(bg, "color/a.svg"); !u.MissingSince.IsZero() {
		t.Errorf("an outage does not make anything missing: %+v", u)
	}
}

func TestRunRefreshesAfterTheDelayAndAgain(t *testing.T) {
	f, fetch := newFake(t)
	f.files["color/a.svg"] = "v1"
	tr, db, _ := newTracker(t, fetch, "color/a.svg")
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { tr.Run(ctx, 10*time.Millisecond, 10*time.Millisecond); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		u, _ := db.Upstream(bg, "color/a.svg")
		f.mu.Lock()
		n := len(f.pagesPaths)
		f.mu.Unlock()
		if u != nil && n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no two refreshes within 2 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop with its context")
	}
}

func TestSourcesForIsThisHostsOwnDistinctSources(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(`
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: worker, edge: true}
  b: {tailnet: 100.64.0.2, role: witness}
services:
  one:
    compose: docker/one
    home: a
    fallbacks: [b]
    logo: x
    icon_targets:
      - {source: color/z.svg, record: true}
      - {source: color/m.svg, verify: {file: x/m.svg}}
      - {source: color/m.svg, verify: {file: y/m.svg}}
      - {source: color/b-only.svg, host: b, record: true}
  two:
    compose: docker/two
    home: b
    logo: y
    icon_targets:
      - {source: color/m.svg, record: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(SourcesFor(m, "a"), ","); got != "color/m.svg,color/z.svg" {
		t.Errorf("a: %s", got)
	}
	if got := strings.Join(SourcesFor(m, "b"), ","); got != "color/b-only.svg,color/m.svg" {
		t.Errorf("b: %s", got)
	}
	if got := SourcesFor(m, "nobody"); len(got) != 0 {
		t.Errorf("a host with no targets: %v", got)
	}
}
