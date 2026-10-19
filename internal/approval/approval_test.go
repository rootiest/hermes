// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package approval

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const fleet = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: m2}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
`

func setup(t *testing.T) (*manifest.Manifest, *state.DB) {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(fleet))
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
	t.Cleanup(func() { db.Close() })
	return m, db
}

var t0 = time.Date(2026, 10, 19, 20, 0, 0, 0, time.UTC)

func token(group, request, verb string) notify.ActionToken {
	return notify.ActionToken{Op: Op, Target: "heracles", Args: map[string]string{"group": group, "request": request, "verb": verb, "kind": "promote"}}
}

func TestAnAnswerIsRecordedOnTheDecider(t *testing.T) {
	m, db := setup(t)
	answer := Answer(m, "heracles", db, func() time.Time { return t0 })
	done, err := answer(context.Background(), token("a", "r7", "allow"), "phone")
	if err != nil || done != "Allow recorded for group a's promote request r7" {
		t.Fatalf("%q %v", done, err)
	}
	rows, _ := db.FailoverAnswers(context.Background(), "a", "r7")
	if len(rows) != 1 || rows[0].Verb != "allow" || rows[0].By != "phone" || rows[0].Channel != "button" || !rows[0].At.Equal(t0) {
		t.Errorf("%+v", rows)
	}
	if done, _ := answer(context.Background(), token("a", "r7", "reject"), "phone"); done != "Reject recorded for group a's promote request r7" {
		t.Errorf("%q", done)
	}
	tk := token("a", "r8", "allow")
	delete(tk.Args, "kind")
	if done, _ := answer(context.Background(), tk, "phone"); !strings.Contains(done, "failover request r8") {
		t.Errorf("no kind: %q", done)
	}
	for name, tk := range map[string]notify.ActionToken{
		"no such group":         token("z", "r1", "allow"),
		"another decider's":     token("b", "r1", "allow"),
		"not a request id":      token("a", "../r1", "allow"),
		"an empty request":      token("a", "", "allow"),
		"not an answer":         token("a", "r1", "hold"),
		"an empty answer":       token("a", "r1", ""),
		"a too long request id": token("a", strings.Repeat("r", 65), "allow"),
	} {
		if _, err := answer(context.Background(), tk, "phone"); err == nil {
			t.Errorf("%s: recorded", name)
		}
	}
	if rows, _ := db.FailoverAnswers(context.Background(), "a", "r1"); len(rows) != 0 {
		t.Errorf("nothing refused is recorded: %+v", rows)
	}
}

func TestTheChannelAsksWithTwoButtonsAndHearsTheAnswers(t *testing.T) {
	_, db := setup(t)
	var sent []notify.Message
	status := state.NotifyDelivered
	c := Channel{Notify: func(_ context.Context, m notify.Message) (notify.Receipt, error) {
		sent = append(sent, m)
		return notify.Receipt{Status: status}, nil
	}, DB: db, Group: "a", Self: "heracles", Expire: 2 * time.Hour}
	if err := c.Send(failover.Ask{Kind: failover.KindPromote, ID: "r3", Title: "Atlas down", Body: "allow?"}); err != nil {
		t.Fatal(err)
	}
	m := sent[0]
	if m.Severity != "critical" || m.Title != "Atlas down" || m.Body != "allow?" || m.Source != "heracles/failover" || m.Key != "failover/a/r3" || len(m.Actions) != 2 {
		t.Fatalf("%+v", m)
	}
	for i, verb := range []string{"allow", "reject"} {
		a := m.Actions[i]
		if a.Op != Op || a.Target != "heracles" || a.Args["group"] != "a" || a.Args["request"] != "r3" || a.Args["verb"] != verb || a.Args["kind"] != "promote" || a.ExpiresIn != 7200 {
			t.Errorf("button %d: %+v", i, a)
		}
	}
	if m.Actions[0].Label != "Allow" || m.Actions[1].Label != "Reject" {
		t.Errorf("labels: %+v", m.Actions)
	}
	status = state.NotifyFailed
	if err := c.Send(failover.Ask{ID: "r4"}); err == nil {
		t.Error("no notifier took it")
	}
	c.Notify = func(context.Context, notify.Message) (notify.Receipt, error) {
		return notify.Receipt{}, errors.New("refused")
	}
	if err := c.Send(failover.Ask{ID: "r5"}); err == nil {
		t.Error("the engine refused it")
	}
	c.Notify = func(context.Context, notify.Message) (notify.Receipt, error) {
		return notify.Receipt{Status: state.NotifyDelivered}, nil
	}
	if err := c.Send(failover.Ask{ID: "bad id"}); err == nil {
		t.Error("a request id that could not come back in a button")
	}
	db.RecordFailoverAnswer(context.Background(), state.FailoverAnswer{Group: "a", Request: "r3", Verb: "allow", At: t0})
	db.RecordFailoverAnswer(context.Background(), state.FailoverAnswer{Group: "b", Request: "r3", Verb: "reject", At: t0})
	if as := c.Answers("r3"); len(as) != 1 || as[0] != (failover.Answer{ID: "r3", Verb: failover.Allow, At: t0}) {
		t.Errorf("this group's answers: %+v", as)
	}
	c.Expire = 0
	sent = nil
	c.Notify = func(_ context.Context, m notify.Message) (notify.Receipt, error) {
		sent = append(sent, m)
		return notify.Receipt{}, nil
	}
	c.Send(failover.Ask{ID: "r6"})
	if sent[0].Actions[0].ExpiresIn != 0 {
		t.Error("no expiry given: the manifest's ttl")
	}
}

func TestStatusGoesToItsRouteAsAnEventNamingTheRequestsNotification(t *testing.T) {
	_, db := setup(t)
	var sent []notify.Message
	c := Channel{Notify: func(_ context.Context, m notify.Message) (notify.Receipt, error) {
		sent = append(sent, m)
		return notify.Receipt{Status: state.NotifyDelivered}, nil
	}, DB: db, Group: "a", Self: "heracles"}
	if err := c.Status("r3", "held"); err != nil {
		t.Fatal(err)
	}
	m := sent[0]
	if m.Route != StatusRoute || m.Event != StatusEvent || !m.NoDedupe || m.Source != "heracles/failover" || m.Key != "failover/a/r3/held" || len(m.Actions) != 0 {
		t.Fatalf("%+v", m)
	}
	if d := m.Data; d["group"] != "a" || d["request"] != "r3" || d["state"] != "held" || d["tag"] != "failover/a/r3" || len(d) != 4 {
		t.Errorf("the tag is the request's key, which its notification is shown under: %+v", d)
	}
	if m.Title == "" || m.Body == "" {
		t.Errorf("a notifier that sends text has something to say: %+v", m)
	}
	if err := c.Status("bad id", "held"); err == nil || len(sent) != 1 {
		t.Error("a request id that is not one")
	}
	c.Notify = func(context.Context, notify.Message) (notify.Receipt, error) {
		return notify.Receipt{}, errors.New("unknown route")
	}
	if err := c.Status("r3", "held"); err == nil {
		t.Error("the engine's refusal is returned")
	}
}
