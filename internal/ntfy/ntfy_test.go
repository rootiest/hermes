// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package ntfy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ntfy.env")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseEnv(t *testing.T) {
	got, err := ParseEnv(strings.NewReader("# comment\n\nexport A=1\nB = \"two words\"\nC='x'\r\nD=\nE=a=b\nnot a pair\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "1", "B": "two words", "C": "x", "D": "", "E": "a=b"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestFromEnvFile(t *testing.T) {
	s, err := FromEnvFile(envFile(t, "NTFY_URL=https://ntfy.example.com/\nNTFY_TOPIC=alerts\nNTFY_TOKEN=tk_secret\n"))
	if err != nil || s.URL != "https://ntfy.example.com" || s.Topic != "alerts" || s.Token != "tk_secret" {
		t.Fatalf("%+v %v", s, err)
	}
	if s, err = FromEnvFile(envFile(t, "NTFY_URL=http://100.64.0.1:2586\nNTFY_TOPIC=alerts\n")); err != nil || s.Token != "" {
		t.Errorf("a token is optional: %+v %v", s, err)
	}
	for name, body := range map[string]string{
		"no url":        "NTFY_TOPIC=alerts\nNTFY_TOKEN=tk_secret\n",
		"not http":      "NTFY_URL=ftp://x\nNTFY_TOPIC=alerts\nNTFY_TOKEN=tk_secret\n",
		"no topic":      "NTFY_URL=https://x.test\nNTFY_TOKEN=tk_secret\n",
		"a topic path":  "NTFY_URL=https://x.test\nNTFY_TOPIC=a/b\nNTFY_TOKEN=tk_secret\n",
		"a topic query": "NTFY_URL=https://x.test\nNTFY_TOPIC=a?b\nNTFY_TOKEN=tk_secret\n",
	} {
		_, err := FromEnvFile(envFile(t, body))
		if err == nil {
			t.Errorf("%s must be refused", name)
		} else if strings.Contains(err.Error(), "tk_secret") {
			t.Errorf("%s: the token is in the error: %v", name, err)
		}
	}
	if _, err := FromEnvFile(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("a missing file")
	}
}

func TestSend(t *testing.T) {
	var gotPath, gotAuth, gotTitle, gotTags, gotPrio, gotBody string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath, gotAuth, gotTitle, gotTags, gotPrio, gotBody = r.Method+" "+r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Title"), r.Header.Get("Tags"), r.Header.Get("Priority"), string(b)
		w.WriteHeader(status)
		if status != http.StatusOK {
			w.Write([]byte(`{"error":"unauthorized"}`))
		}
	}))
	defer srv.Close()
	s := &Sender{URL: srv.URL, Topic: "alerts", Token: "tk_secret"}
	if err := s.Send(context.Background(), Message{Title: "Icons: 2 out of date", Body: "line 1\nline 2", Tags: []string{"art", "warning"}, Priority: 3}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "POST /alerts" || gotAuth != "Bearer tk_secret" || gotTitle != "Icons: 2 out of date" || gotTags != "art,warning" || gotPrio != "3" || gotBody != "line 1\nline 2" {
		t.Errorf("sent: %q %q %q %q %q %q", gotPath, gotAuth, gotTitle, gotTags, gotPrio, gotBody)
	}
	// No token, no priority, no title: no such headers.
	s2 := &Sender{URL: srv.URL, Topic: "alerts"}
	s2.Send(context.Background(), Message{Body: "x"})
	if gotAuth != "" || gotPrio != "" || gotTitle != "" {
		t.Errorf("headers only when set: %q %q %q", gotAuth, gotPrio, gotTitle)
	}
	status = http.StatusUnauthorized
	err := s.Send(context.Background(), Message{Body: "x"})
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "tk_secret") {
		t.Errorf("a refusal is an error without the token: %v", err)
	}
	status = http.StatusOK
	calls := 0
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ })
	for name, m := range map[string]Message{
		"a newline in the title": {Title: "bad\nheader", Body: "x"},
		"a non-ASCII title":      {Title: "caf\u00e9", Body: "x"}, // it would be mangled as a header
		"a non-ASCII tag":        {Title: "t", Tags: []string{"caf\u00e9"}, Body: "x"},
	} {
		if err := s.Send(context.Background(), m); err == nil {
			t.Errorf("%s is refused", name)
		}
	}
	if calls != 0 {
		t.Errorf("nothing is sent for a refused message: %d", calls)
	}
}

type failing struct{ msg string }

func (f failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, errString(f.msg) }

type errString string

func (e errString) Error() string { return string(e) }

func TestATransportErrorNeverCarriesTheToken(t *testing.T) {
	s := &Sender{URL: "http://ntfy.test", Topic: "alerts", Token: "tk_secret", HTTP: &http.Client{Transport: failing{"dial failed (sent Authorization: Bearer tk_secret)"}}}
	err := s.Send(context.Background(), Message{Body: "x"})
	if err == nil || strings.Contains(err.Error(), "tk_secret") || !strings.Contains(err.Error(), "<token>") {
		t.Errorf("redacted: %v", err)
	}
}

// A sender with no token (an unauthenticated ntfy) must not rewrite its errors: an empty token matches between every character.
func TestATransportErrorFromASenderWithoutATokenIsLeftAlone(t *testing.T) {
	s := &Sender{URL: "http://ntfy.test", Topic: "alerts", HTTP: &http.Client{Transport: failing{"dial failed"}}}
	err := s.Send(context.Background(), Message{Body: "x"})
	if err == nil || !strings.Contains(err.Error(), "dial failed") || strings.Contains(err.Error(), "<token>") {
		t.Errorf("%v", err)
	}
}

func TestALinkOpensWhenTheNotificationIsTapped(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = append(got, r.Header.Get("Click")) }))
	defer srv.Close()
	s := &Sender{URL: srv.URL, Topic: "t"}
	if err := s.Send(context.Background(), Message{Body: "b", Click: "https://hermes.example.org/r/1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(context.Background(), Message{Body: "b", Click: "https://x/\r\nEvil: 1"}); err == nil {
		t.Error("a link with a line break")
	}
	if len(got) != 1 || got[0] != "https://hermes.example.org/r/1" {
		t.Errorf("%q", got)
	}
}
