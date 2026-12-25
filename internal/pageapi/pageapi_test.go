// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package pageapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

func TestPagesOf(t *testing.T) {
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"a": {Tailnet: "100.64.0.1"}, "b": {Tailnet: "100.64.0.2"}}}
	if p := PagesOf(m); p != nil {
		t.Errorf("no status page: %v", p)
	}
	m.StatusPage = &manifest.StatusPage{Hosts: []string{"b", "a"}, Port: 9000}
	if p := PagesOf(m); len(p) != 2 || p[0] != (Page{Host: "b", URL: "http://100.64.0.2:9000"}) || p[1].Host != "a" {
		t.Errorf("%v", p)
	}
}

// A page refuses a field it does not know, so a message says only what it has.
func TestMessageLeavesOutWhatIsEmpty(t *testing.T) {
	b, _ := json.Marshal(Message{ID: "0123456789", At: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), To: []string{"public"}, Severity: "info", Text: "x"})
	if want := `{"id":"0123456789","at":"2026-12-24T12:00:00Z","to":["public"],"severity":"info","text":"x"}`; string(b) != want {
		t.Errorf("%s", b)
	}
	b, _ = json.Marshal(Message{Title: "T", Link: "https://h.example.org/r/1"})
	if !strings.Contains(string(b), `"title":"T"`) || !strings.Contains(string(b), `"link":"https://h.example.org/r/1"`) {
		t.Errorf("%s", b)
	}
}

func TestPostAndDelete(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		switch {
		case strings.Contains(string(b), "refused"):
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"the text is refused"}`)
		case strings.Contains(string(b), "broken"):
			http.Error(w, "<html>", http.StatusBadGateway)
		case strings.HasSuffix(r.URL.Path, "/unknown-1"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/failing-1"):
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	ctx, hc := t.Context(), srv.Client()
	if err := Post(ctx, hc, srv.URL, "tok", Message{Text: "fine"}); err != nil || got[0] != "POST /messages Bearer tok" {
		t.Errorf("%v %v", err, got)
	}
	if err := Post(ctx, hc, srv.URL, "tok", Message{Text: "refused"}); err == nil || err.Error() != "the text is refused" {
		t.Errorf("the page's own words: %v", err)
	}
	if err := Post(ctx, hc, srv.URL, "tok", Message{Text: "broken"}); err == nil || err.Error() != "answered 502" {
		t.Errorf("%v", err)
	}
	if found, err := Delete(ctx, hc, srv.URL, "tok", "message-1"); !found || err != nil || got[3] != "DELETE /messages/message-1 Bearer tok" {
		t.Errorf("%v %v %v", found, err, got)
	}
	if found, err := Delete(ctx, hc, srv.URL, "tok", "unknown-1"); found || err != nil {
		t.Errorf("one the page never had is no error: %v %v", found, err)
	}
	if found, err := Delete(ctx, hc, srv.URL, "tok", "failing-1"); found || err == nil {
		t.Errorf("%v %v", found, err)
	}
}
