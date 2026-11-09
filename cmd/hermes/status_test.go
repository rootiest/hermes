// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
)

const statusManifest = `version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness}
  b: {tailnet: 100.64.0.2, role: worker}
services: {}
status_page: {hosts: [a, b], secret: status-messages}
`

// statusRig writes a manifest and a secrets file, and points the pages at one fake page that remembers the posts.
func statusRig(t *testing.T, status int) (func(string, ...string) []string, *[]statuspage.Message) {
	t.Helper()
	dir := t.TempDir()
	mf, sf := filepath.Join(dir, "manifest.yaml"), filepath.Join(dir, "secrets.yaml")
	if err := os.WriteFile(mf, []byte(statusManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf, []byte("notifiers:\n  status-messages: a-long-enough-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []statuspage.Message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer a-long-enough-token" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			var m statuspage.Message
			json.NewDecoder(r.Body).Decode(&m)
			got = append(got, m)
		}
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			w.Write([]byte(`{"messages":[]}`))
		}
	}))
	t.Cleanup(srv.Close)
	old := statusPagesOf
	statusPagesOf = func(*manifest.Manifest) []statuspage.Page { return []statuspage.Page{{Host: "a", URL: srv.URL}} }
	t.Cleanup(func() { statusPagesOf = old })
	return func(verb string, more ...string) []string {
		return append([]string{"status", verb, "--manifest", mf, "--secrets", sf}, more...)
	}, &got
}

func TestStatusPost(t *testing.T) {
	args, got := statusRig(t, http.StatusCreated)
	code, out, errs := hermes(t, args("post", "--to", "public", "--severity", "warn", "Photos", "is", "down"))
	if code != 0 || !strings.HasPrefix(out, "Posted ") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if len(*got) != 1 || (*got)[0].Text != "Photos is down" || (*got)[0].Severity != "warn" || (*got)[0].By == "" {
		t.Errorf("%+v", *got)
	}
}

func TestStatusPostFailureExitsOne(t *testing.T) {
	args, _ := statusRig(t, http.StatusBadGateway)
	if code, _, errs := hermes(t, args("post", "--to", "public", "hello")); code != 1 || !strings.Contains(errs, "Not posted") {
		t.Fatalf("%d %q", code, errs)
	}
}

func TestStatusRefusesBeforeSending(t *testing.T) {
	args, got := statusRig(t, http.StatusCreated)
	for name, a := range map[string][]string{
		"no audience":     args("post", "hello"),
		"no text":         args("post", "--to", "public"),
		"flag after text": args("post", "--to", "public", "hello", "--severity", "warn"),
		"delete no id":    args("delete"),
		"sync arg":        args("sync", "x"),
		"list arg":        args("list", "x"),
	} {
		if code, _, _ := hermes(t, a); code != 2 {
			t.Errorf("%s: %d", name, code)
		}
	}
	if len(*got) != 0 {
		t.Errorf("sent: %+v", *got)
	}
	if code, _, _ := hermes(t, []string{"status", "bogus"}); code != 2 {
		t.Errorf("unknown verb: %d", code)
	}
}

func TestStatusHelpActsOnNothing(t *testing.T) {
	args, got := statusRig(t, http.StatusCreated)
	for _, a := range [][]string{{"status", "-h"}, {"status", "--help"}, {"status", "help"}, {"status", "post", "-h"}, args("post", "--help")} {
		if code, out, _ := hermes(t, a); code != 0 || !strings.Contains(out, "hermes status post") {
			t.Errorf("%v: %d %q", a, code, out)
		}
	}
	if len(*got) != 0 {
		t.Errorf("help sent: %+v", *got)
	}
}

func TestStatusListAndJSON(t *testing.T) {
	args, _ := statusRig(t, http.StatusOK)
	if code, out, _ := hermes(t, args("list")); code != 0 || !strings.Contains(out, "No messages") {
		t.Fatalf("%d %q", code, out)
	}
	if code, out, _ := hermes(t, args("list", "--json")); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("%d %q", code, out)
	}
}

func TestStatusSecretMissing(t *testing.T) {
	args, _ := statusRig(t, http.StatusCreated)
	a := args("list")
	dir := t.TempDir()
	empty := filepath.Join(dir, "s.yaml")
	os.WriteFile(empty, []byte("notifiers: {}\n"), 0o600)
	a[len(a)-1] = empty
	if code, _, errs := hermes(t, a); code != 1 || !strings.Contains(errs, "status-messages") {
		t.Fatalf("%d %q", code, errs)
	}
}

func TestStatusCommanderIsOffWithoutItsSecret(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(statusManifest))
	if err != nil {
		t.Fatal(err)
	}
	if newStatusCommander(m, "a", t.TempDir()) != nil {
		t.Error("a commander with no command_secret")
	}
	m.StatusPage.CommandSecret = "slash"
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "hermes")
	os.MkdirAll(dir, 0o700)
	t.Setenv("HOME", home)
	c := newStatusCommander(m, "a", home)
	if c == nil || c.CheckToken("anything-at-all") {
		t.Fatal("a token was accepted with no secrets file")
	}
	os.WriteFile(filepath.Join(dir, "notify-secrets.yaml"), []byte("notifiers:\n  slash: the-slash-token\n"), 0o600)
	if !c.CheckToken("the-slash-token") || c.CheckToken("the-slash-tokex") {
		t.Error("the token check")
	}
	if !strings.Contains(c.Run(t.Context(), "list", "x"), "not set up") {
		t.Error("Run with no page secret")
	}
}

// statusNotifyRig is statusRig with a host that takes what a device asks it to send: the tests run on a machine that is no host of the manifest.
func statusNotifyRig(t *testing.T) (func(string, ...string) []string, *[]statuspage.Message, *[]notify.Message) {
	t.Helper()
	args, posts := statusRig(t, http.StatusCreated)
	var sent []notify.Message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status/notify" || r.Header.Get("Authorization") != "Bearer a-long-enough-token" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		var n notify.Message
		json.NewDecoder(r.Body).Decode(&n)
		sent = append(sent, n)
		json.NewEncoder(w).Encode(notify.Receipt{Status: state.NotifyDelivered, Route: "warn"})
	}))
	t.Cleanup(srv.Close)
	old := statusHostsOf
	statusHostsOf = func(*manifest.Manifest) []statuspage.Page { return []statuspage.Page{{Host: "a", URL: srv.URL}} }
	t.Cleanup(func() { statusHostsOf = old })
	return args, posts, &sent
}

func TestStatusPostAndNotify(t *testing.T) {
	args, posts, sent := statusNotifyRig(t)
	code, out, errs := hermes(t, args("post", "--to", "public", "--severity", "warn", "--notify", "yes", "Photos", "is", "down"))
	if code != 0 || !strings.Contains(out, "Posted ") || !strings.Contains(out, "Notification sent") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if len(*posts) != 1 || (*posts)[0].Text != "Photos is down" || len(*sent) != 1 || (*sent)[0].Body != "Photos is down" || (*sent)[0].Severity != "warn" {
		t.Errorf("%+v %+v", *posts, *sent)
	}
}

func TestStatusNotifyAlone(t *testing.T) {
	args, posts, sent := statusNotifyRig(t)
	code, out, errs := hermes(t, args("post", "--to", "none", "--notify", "true", "Only", "for", "the", "phone"))
	if code != 0 || strings.Contains(out, "Posted") || !strings.Contains(out, "Notification sent") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if len(*posts) != 0 || len(*sent) != 1 || (*sent)[0].Title == "" {
		t.Errorf("%+v %+v", *posts, *sent)
	}
}

func TestStatusPostWithoutNotifyDoesNotNotify(t *testing.T) {
	args, posts, sent := statusNotifyRig(t)
	for _, a := range [][]string{args("post", "--to", "public", "hello"), args("post", "--to", "public", "--notify", "no", "hello")} {
		if code, _, errs := hermes(t, a); code != 0 {
			t.Fatalf("%d %q", code, errs)
		}
	}
	if len(*posts) != 2 || len(*sent) != 0 {
		t.Errorf("%+v %+v", *posts, *sent)
	}
}

func TestStatusNotifyRefusals(t *testing.T) {
	args, posts, sent := statusNotifyRig(t)
	for name, a := range map[string][]string{
		"goes nowhere":  args("post", "--to", "none", "hello"),
		"notify no":     args("post", "--to", "none", "--notify", "off", "hello"),
		"not yes or no": args("post", "--to", "public", "--notify", "maybe", "hello"),
		"after text":    args("post", "--to", "public", "hello", "--notify", "yes"),
	} {
		if code, _, _ := hermes(t, a); code != 2 {
			t.Errorf("%s: %d", name, code)
		}
	}
	if len(*posts)+len(*sent) != 0 {
		t.Errorf("%+v %+v", *posts, *sent)
	}
}

func TestHostSenderNamesThisHost(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(statusManifest))
	if err != nil {
		t.Fatal(err)
	}
	m.Notifiers = map[string]manifest.Notifier{"n": {Kind: manifest.NotifierNtfy, Topic: "t", Endpoints: []string{"https://ntfy.example"}}}
	e, err := notify.New(notify.Config{Manifest: m, Self: "a"})
	if err != nil {
		t.Fatal(err)
	}
	sink := notify.NewSink()
	e.Adapters["n"] = sink.Adapter("n")
	rc, err := hostSender(e)(t.Context(), notify.Message{Source: "status", Severity: "warn", Title: "T", Body: "B"})
	if err != nil || rc.Status != state.NotifyDelivered {
		t.Fatalf("%+v %v", rc, err)
	}
	if d := sink.Deliveries(); len(d) != 1 || d[0].Message.Source != "a/status" {
		t.Errorf("%+v", d)
	}
}
