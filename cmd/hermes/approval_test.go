// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/approval"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type phone struct{}

func (phone) Identify(*http.Request) (api.Identity, bool) {
	return api.Identity{Name: "pixel", Kind: "device"}, true
}

// The whole path of an approval: the decider asks through the engine, the engine signs the buttons with the host key, the phone presses Allow, the
// API checks and uses the token, and the answer is in the decider's state database where the policy reads it.
func TestAnApprovalFromTheButtonToTheDecider(t *testing.T) {
	ctx := context.Background()
	k, err := hostkey.Generate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	y := `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: m2}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m, keys: ["` + k.Public() + `"]}
failover_groups:
  a: {home: atlas, backups: [heracles]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
notifiers:
  ntfy: {kind: ntfy, topic: alerts, endpoints: ["http://sink"]}
notifications:
  routes: {critical: {notifiers: [ntfy]}}
  actions: {ops: [failover.answer], ttl: 2h}
`
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e, err := notify.New(notify.Config{Manifest: m, Self: "heracles", Store: db})
	if err != nil {
		t.Fatal(err)
	}
	sink := notify.NewSink()
	e.Adapters["ntfy"] = sink.Adapter("ntfy")
	e.Key, e.Sign, e.ActionsEnabled = k, hostSigner(k, "heracles"), true

	ch := approval.Channel{Notify: e.Send, DB: db, Group: "a", Self: "heracles"}
	if err := ch.Send(failover.Ask{Kind: failover.KindPromote, ID: "r1", Title: "Atlas down", Body: "allow?"}); err != nil {
		t.Fatal(err)
	}
	d := sink.Deliveries()
	if len(d) != 1 || len(d[0].Message.Rendered) != 2 {
		t.Fatalf("one message with two signed buttons: %+v", d)
	}
	allow, reject := d[0].Message.Rendered[0], d[0].Message.Rendered[1]

	a := newActor(e, map[string]op{approval.Op: approval.Answer(m, "heracles", db, e.Now)})
	srv := (&api.Server{Auth: phone{}, Act: a}).Handler()
	press := func(tok string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"token": tok})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/act", strings.NewReader(string(body))))
		return rec
	}
	// the link's page first: it does not use the token
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/act/confirm?token="+allow.Token, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "failover.answer") {
		t.Fatalf("the confirmation page: %d %s", rec.Code, rec.Body)
	}
	if rec := press(allow.Token); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Allow recorded for group a's promote request r1") {
		t.Fatalf("Allow: %d %s", rec.Code, rec.Body)
	}
	if as := ch.Answers("r1"); len(as) != 1 || as[0].Verb != failover.Allow {
		t.Fatalf("the policy hears it: %+v", as)
	}
	if rows, _ := db.FailoverAnswers(ctx, "a", "r1"); rows[0].By != "pixel" {
		t.Errorf("who pressed: %+v", rows)
	}
	if rec := press(allow.Token); rec.Code != http.StatusConflict {
		t.Errorf("pressed twice: %d %s", rec.Code, rec.Body)
	}
	if rec := press(reject.Token); rec.Code != http.StatusOK {
		t.Errorf("then Reject (the newest answer counts): %d %s", rec.Code, rec.Body)
	}
	if as := ch.Answers("r1"); len(as) != 2 || as[1].Verb != failover.Reject {
		t.Errorf("%+v", as)
	}
	// a token signed by a key the manifest does not list, or for another host, or tampered with
	other, _ := hostkey.Generate(filepath.Join(t.TempDir(), "other.key"))
	forged, _ := notify.SignToken(other.Sign, notify.ActionToken{Op: approval.Op, Target: "heracles", IssuedBy: "heracles", Expires: e.Now().Add(1e12).Unix(),
		Args: map[string]string{"group": "a", "request": "r2", "verb": "allow"}})
	elsewhere, _ := notify.SignToken(k.Sign, notify.ActionToken{Op: approval.Op, Target: "atlas", IssuedBy: "heracles", Expires: e.Now().Add(1e12).Unix(),
		Args: map[string]string{"group": "a", "request": "r2", "verb": "allow"}})
	unknownOp, _ := notify.SignToken(k.Sign, notify.ActionToken{Op: "witness.adopt", Target: "heracles", IssuedBy: "heracles", Expires: e.Now().Add(1e12).Unix()})
	for name, c := range map[string]struct {
		tok  string
		code int
	}{
		"another key":        {forged, http.StatusBadRequest},
		"another host's":     {elsewhere, http.StatusMisdirectedRequest},
		"tampered":           {allow.Token[:len(allow.Token)-4] + "AAAA", http.StatusBadRequest},
		"an op not run here": {unknownOp, http.StatusUnprocessableEntity},
	} {
		if rec := press(c.tok); rec.Code != c.code {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rows, _ := db.FailoverAnswers(ctx, "a", "r2"); len(rows) != 0 {
		t.Errorf("nothing refused is recorded: %+v", rows)
	}
	// an operation this host does not run is refused before its token is used: the same token is refused the same way again, not as used
	if rec := press(unknownOp); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("its nonce was not used: %d %s", rec.Code, rec.Body)
	}
}

func TestFailoverAskIsADrillOnTheDeciderOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.yaml")
	y := `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: m2}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m}
failover_groups:
  a: {home: atlas, backups: [heracles]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
`
	if err := writeFile(path, y); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, string) {
		var out, errb strings.Builder
		code := runFailover(append([]string{"ask", "--manifest", path, "--state", filepath.Join(dir, "s.db")}, args...), &out, &errb)
		return code, errb.String()
	}
	if code, msg := run("a"); code != 2 || !strings.Contains(msg, "only drills") {
		t.Errorf("without --drill: %d %s", code, msg)
	}
	if code, msg := run("--drill", "--host", "atlas", "a"); code != 1 || !strings.Contains(msg, "decided by [heracles]") {
		t.Errorf("not the decider: %d %s", code, msg)
	}
	if code, msg := run("--drill", "--host", "heracles", "z"); code != 1 || !strings.Contains(msg, "no failover group") {
		t.Errorf("no group: %d %s", code, msg)
	}
}

func writeFile(path, s string) error { return os.WriteFile(path, []byte(s), 0o600) }
