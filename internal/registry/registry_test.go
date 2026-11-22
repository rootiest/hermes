// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLocateFindsTheRegistry(t *testing.T) {
	for ref, want := range map[string]string{
		"postgres:16":                            "registry-1.docker.io library/postgres",
		"docker.io/library/postgres:16@sha256:x": "registry-1.docker.io library/postgres",
		"docker.io/gitea/runner:6.0.0":           "registry-1.docker.io gitea/runner",
		"binwiederhier/ntfy:v2.37.2":             "registry-1.docker.io binwiederhier/ntfy",
		"ghcr.io/immich-app/immich-server:v3":    "ghcr.io immich-app/immich-server",
		"localhost:5000/team/app:v1":             "localhost:5000 team/app",
	} {
		h, p := Locate(ref)
		if h+" "+p != want {
			t.Errorf("Locate(%q) = %s %s, want %s", ref, h, p, want)
		}
	}
}

// fakeRegistry answers as Docker Hub and ghcr.io do: 401 with a Bearer challenge without a token, a token from the realm, tags in pages.
func fakeRegistry(t *testing.T) (*httptest.Server, *int32) {
	t.Helper()
	var tokens int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.URL.Query().Get("scope") != "repository:library/postgres:pull" || r.URL.Query().Get("service") != "reg" {
				http.Error(w, "bad scope "+r.URL.RawQuery, 400)
				return
			}
			atomic.AddInt32(&tokens, 1)
			_, _ = w.Write([]byte(`{"token":"tok"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:library/postgres:pull"`)
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/v2/library/postgres/tags/list" && r.URL.Query().Get("last") == "":
			w.Header().Set("Link", `</v2/library/postgres/tags/list?last=16.16&n=1000>; rel="next"`)
			_, _ = w.Write([]byte(`{"name":"library/postgres","tags":["16","16.16"]}`))
		case r.URL.Path == "/v2/library/postgres/tags/list":
			_, _ = w.Write([]byte(`{"name":"library/postgres","tags":["16.17","latest"]}`))
		case r.URL.Path == "/v2/library/postgres/manifests/16.17" && r.Method == http.MethodHead:
			if !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json") {
				http.Error(w, "accept", 400)
				return
			}
			w.Header().Set("Docker-Content-Digest", "sha256:aaa")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &tokens
}

func TestTagsFollowPagesWithAnAnonymousToken(t *testing.T) {
	srv, tokens := fakeRegistry(t)
	c := New()
	c.Base = func(string) string { return srv.URL }
	tags, err := c.Tags(context.Background(), "postgres:16.16")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tags, []string{"16", "16.16", "16.17", "latest"}) {
		t.Errorf("tags: %v", tags)
	}
	d, err := c.Digest(context.Background(), "docker.io/library/postgres:16.16@sha256:old", "16.17")
	if err != nil || d != "sha256:aaa" {
		t.Errorf("digest: %q %v", d, err)
	}
	if _, err := c.Tags(context.Background(), "postgres"); err != nil {
		t.Fatal(err)
	}
	if *tokens != 1 {
		t.Errorf("one token for the repository, and the answers are remembered: %d", *tokens)
	}
	if _, err := c.Digest(context.Background(), "postgres", "99"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing tag: %v", err)
	}
}

func TestBasicChallengeIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="private"`)
		w.WriteHeader(401)
	}))
	defer srv.Close()
	c := New()
	c.Base = func(string) string { return srv.URL }
	if _, err := c.Tags(context.Background(), "git.example.com/me/app:1"); err == nil || !strings.Contains(err.Error(), "only public images") {
		t.Errorf("a registry that wants credentials: %v", err)
	}
}

func TestParseParams(t *testing.T) {
	p := parseParams(`realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:a/b:pull,push"`)
	if p["realm"] != "https://auth.docker.io/token" || p["service"] != "registry.docker.io" || p["scope"] != "repository:a/b:pull,push" {
		t.Errorf("%v", p)
	}
}

func TestTooManyRequestsWaitsAndAsksAgain(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"tags":["1.0.0"]}`))
	}))
	defer srv.Close()
	c := New()
	c.Base = func(string) string { return srv.URL }
	var waited []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { waited = append(waited, d); return nil }
	tags, err := c.Tags(context.Background(), "ghcr.io/me/app:1.0.0")
	if err != nil || len(tags) != 1 || len(waited) != 1 {
		t.Errorf("%v %v %v", tags, err, waited)
	}
}

func TestATagListTooLongIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `</v2/me/app/tags/list?last=x&n=1000>; rel="next"`)
		_, _ = w.Write([]byte(`{"tags":["commit-1"]}`))
	}))
	defer srv.Close()
	c := New()
	c.Base = func(string) string { return srv.URL }
	if _, err := c.Tags(context.Background(), "ghcr.io/me/app:v3"); !errors.Is(err, ErrTooMany) {
		t.Errorf("an endless list: %v", err)
	}
}
