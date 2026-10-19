// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// actionRig is an engine that may carry actions: enabled, with a manifest allowing two operations, a key of its own that the manifest lists, and hosts h1
// and atlas.
func actionRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, &manifest.Notifications{Actions: &manifest.NotifyActions{Ops: []string{"failover.takeover", "witness.adopt"}, TTL: "30m"}})
	r.e.Manifest.Hosts["atlas"] = manifest.Host{Tailnet: "100.64.0.7"}
	r.e.ActionsEnabled, r.e.Relay = true, false
	giveKey(t, r.e)
	return r
}

func take() Action {
	return Action{Label: "Take over", Op: "failover.takeover", Target: "atlas", Args: map[string]string{"unit": "ha"}}
}

func TestActionsAreRefusedUntilM4AndUnlessTheManifestAllowsThem(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	giveKey(t, r.e)
	if _, err := r.e.Send(context.Background(), Message{Body: "x", Actions: []Action{take()}}); err == nil || !strings.Contains(err.Error(), "M4") {
		t.Errorf("by default no engine carries actions, a button that leads nowhere is worse than none: %v", err)
	}
	r.e.ActionsEnabled = true
	if _, err := r.e.Send(context.Background(), Message{Body: "x", Actions: []Action{take()}}); err == nil || !strings.Contains(err.Error(), "notifications.actions.ops") {
		t.Errorf("enabled but the manifest allows none: %v", err)
	}
	if len(r.sink.Deliveries()) != 0 {
		t.Error("nothing was sent")
	}
	// a message with no actions is never affected
	if rc := r.send(Message{Body: "plain"}); rc.Status != state.NotifyDelivered {
		t.Errorf("%+v", rc)
	}
}

func TestWhichActionsAreAllowed(t *testing.T) {
	r := actionRig(t)
	long := strings.Repeat("x", maxLabel+1)
	args := map[string]string{}
	for i := 0; i < maxArgs+1; i++ {
		args[string(rune('a'+i))] = "v"
	}
	for name, c := range map[string]struct {
		acts []Action
		want string
	}{
		"an op the manifest does not list":   {[]Action{{Label: "Wipe", Op: "disk.wipe"}}, "not one of the operations the manifest allows"},
		"no label":                           {[]Action{{Label: " ", Op: "failover.takeover"}}, "label"},
		"a long label":                       {[]Action{{Label: long, Op: "failover.takeover"}}, "label"},
		"four actions":                       {[]Action{take(), take(), take(), take()}, "at most 3"},
		"too many arguments":                 {[]Action{{Label: "x", Op: "failover.takeover", Args: args}}, "arguments"},
		"a long argument":                    {[]Action{{Label: "x", Op: "failover.takeover", Args: map[string]string{"k": strings.Repeat("v", maxArgText+1)}}}, "argument"},
		"a host that is not in the manifest": {[]Action{{Label: "x", Op: "failover.takeover", Target: "mars"}}, `"mars" is not a host`},
		"expires_in beyond the ttl":          {[]Action{{Label: "x", Op: "failover.takeover", ExpiresIn: 31 * 60}}, "expires_in is seconds"},
		"a negative expires_in":              {[]Action{{Label: "x", Op: "failover.takeover", ExpiresIn: -1}}, "expires_in"},
	} {
		if _, err := r.e.Send(context.Background(), Message{Body: "x", Actions: c.acts}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// no key on this host, or one the manifest does not list: the host that is pressed could not check what it signs
	key := r.e.Key
	r.e.Key = nil
	if _, err := r.e.Send(context.Background(), Message{Body: "x", Actions: []Action{take()}}); err == nil || !strings.Contains(err.Error(), "hermes keys init") {
		t.Errorf("%v", err)
	}
	r.e.Key = newKey(t)
	if _, err := r.e.Send(context.Background(), Message{Body: "x", Actions: []Action{take()}}); err == nil || !strings.Contains(err.Error(), "hosts.h1.keys") {
		t.Errorf("%v", err)
	}
	r.e.Key = key
	if len(r.sink.Deliveries()) != 0 {
		t.Fatal("none of those was sent")
	}
	// three good ones, one with its own time
	rc := r.send(Message{Body: "x", Actions: []Action{take(), {Label: "Adopt", Op: "witness.adopt", ExpiresIn: 600}, {Label: "Keep", Op: "witness.adopt"}}})
	if rc.Status != state.NotifyDelivered {
		t.Errorf("%+v", rc)
	}
}

func TestEachActionIsSignedForItsTargetAndCanBeVerifiedThere(t *testing.T) {
	r := actionRig(t)
	r.send(Message{Source: "h1/failover", Body: "x", Actions: []Action{take(), {Label: "Adopt", Op: "witness.adopt", ExpiresIn: 600}}})
	got := r.sink.Deliveries()[0].Message.Rendered
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	// the host that runs it is the one that verifies, with h1's key from its manifest; it holds no secret of h1's
	atlas := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	atlas.e.Self = "atlas"
	atlas.e.Manifest.Hosts["h1"] = r.e.Manifest.Hosts["h1"]
	atlas.e.Now = func() time.Time { return t0.Add(time.Minute) }
	tok, err := atlas.e.VerifyAction(context.Background(), got[0].Token)
	if err != nil || tok.Op != "failover.takeover" || tok.Target != "atlas" || tok.Args["unit"] != "ha" || tok.IssuedBy != "h1" || tok.Expires != t0.Add(30*time.Minute).Unix() {
		t.Fatalf("%+v %v", tok, err)
	}
	if _, err := atlas.e.VerifyAction(context.Background(), got[0].Token); !errors.Is(err, ErrReplayToken) {
		t.Errorf("once: %v", err)
	}
	// the second action defaults its target to the sending host, with its own time
	h1 := newRig(t, map[string]manifest.Notifier{"n": ntfyN("")}, nil)
	h1.e.Manifest.Hosts["h1"] = r.e.Manifest.Hosts["h1"]
	h1.e.Now = func() time.Time { return t0.Add(time.Minute) }
	tok, err = h1.e.VerifyAction(context.Background(), got[1].Token)
	if err != nil || tok.Target != "h1" || tok.Expires != t0.Add(10*time.Minute).Unix() || got[1].Target != "h1" {
		t.Errorf("%+v %v", tok, err)
	}
	if _, err := atlas.e.VerifyAction(context.Background(), got[1].Token); !errors.Is(err, ErrWrongTarget) {
		t.Errorf("a token for h1 is refused by atlas: %v", err)
	}
	// where a press goes
	if got[0].BaseURL != "http://100.64.0.7:8421" || got[0].Confirm != ConfirmLink("http://100.64.0.7:8421", got[0].Token) {
		t.Errorf("%+v", got[0])
	}
	// a caller cannot bring rendered actions of its own: the field is not read
	var m Message
	if err := json.Unmarshal([]byte(`{"body":"x","Rendered":[{"Token":"forged"}],"rendered":[{"Token":"forged"}]}`), &m); err != nil || len(m.Rendered) != 0 {
		t.Errorf("%+v %v", m, err)
	}
}

func TestAMessageQueuedWithActionsIsSentWithFreshTokens(t *testing.T) {
	r := actionRig(t)
	r.sink.Fail("*", errors.New("down"))
	rc := r.send(Message{Body: "x", Actions: []Action{take()}})
	if rc.Status != state.NotifyQueued {
		t.Fatal(rc)
	}
	r.sink.Fail("*", nil)
	r.now = r.now.Add(20 * time.Minute)
	if n := r.drain(); n != 1 {
		t.Fatalf("%d", n)
	}
	got := r.sink.Deliveries()[0].Message.Rendered
	if len(got) != 1 || got[0].Op != "failover.takeover" || got[0].Args["unit"] != "ha" {
		t.Fatalf("%+v", got)
	}
	tok, err := VerifyToken(context.Background(), r.e.Manifest.HostPublicKeys, got[0].Token, "atlas", r.now.Add(time.Minute), nil)
	if err != nil || tok.Expires != r.now.Add(30*time.Minute).Unix() {
		t.Errorf("a message that waited 20 minutes is pressable for the full ttl: %+v %v", tok, err)
	}
}

func TestActionsTravelWithARelayAndAreSignedByTheHostThatSendsIt(t *testing.T) {
	peers, port := newPeers(t, "atlas")
	for _, p := range peers {
		p.r.e.ActionsEnabled = true
		p.r.e.policy.Actions = &manifest.NotifyActions{Ops: []string{"failover.takeover"}}
		p.r.e.Manifest.Hosts["h1"] = manifest.Host{Tailnet: "100.64.0.1"}
		giveKey(t, p.r.e)
	}
	r := relayRig(t, peers, port)
	r.e.ActionsEnabled = true
	giveKey(t, r.e)
	r.e.policy.Actions = &manifest.NotifyActions{Ops: []string{"failover.takeover"}}
	rc := r.send(Message{Source: "h1", Body: "x", Actions: []Action{{Label: "Take over", Op: "failover.takeover"}}})
	if rc.Status != state.NotifyDelivered {
		t.Fatalf("%+v", rc)
	}
	asks := peers[0].asks()
	if len(asks) != 1 || len(asks[0].Actions) != 1 || asks[0].Actions[0].Op != "failover.takeover" {
		t.Fatalf("the unrendered actions are what is relayed: %+v", asks)
	}
	got := peers[0].r.sink.Deliveries()[0].Message.Rendered
	if len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	// h1 checks it with atlas's key, as its manifest lists it
	h1keys := func(h string) []ed25519.PublicKey { return peers[0].r.e.Manifest.HostPublicKeys(h) }
	tok, err := VerifyToken(context.Background(), h1keys, got[0].Token, "h1", t0, nil)
	if err != nil || tok.IssuedBy != "atlas" || tok.Target != "h1" {
		t.Errorf("the button runs on the host the message came from and is signed by the host that sent it: %+v %v", tok, err)
	}
	if _, err := VerifyToken(context.Background(), r.e.Manifest.HostPublicKeys, got[0].Token, "h1", t0, nil); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("h1's own key did not sign it: %v", err)
	}
}

func TestNtfyRendersEachActionAsAnHTTPButton(t *testing.T) {
	var hdr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header.Get("Actions")
		io.Copy(io.Discard, r.Body)
	}))
	defer srv.Close()
	acts := []RenderedAction{
		{Action: Action{Label: "Take, over; now"}, Token: "pay.sig", BaseURL: "http://100.64.0.7:8421/"},
		{Action: Action{Label: "Keep"}, Token: "pay2.sig2", BaseURL: "http://100.64.0.1:8421"},
	}
	if err := (&NtfyAdapter{Topic: "t"}).Send(context.Background(), srv.URL, "", Message{Severity: "warn", Body: "x", Rendered: acts}); err != nil {
		t.Fatal(err)
	}
	want := `http, Take over now, http://100.64.0.7:8421/v1/act, method=POST, headers.Content-Type=application/json, body='{"token":"pay.sig"}', clear=true; ` +
		`http, Keep, http://100.64.0.1:8421/v1/act, method=POST, headers.Content-Type=application/json, body='{"token":"pay2.sig2"}', clear=true`
	if hdr != want {
		t.Errorf("got  %s\nwant %s", hdr, want)
	}
	hdr = "unset"
	(&NtfyAdapter{Topic: "t"}).Send(context.Background(), srv.URL, "", Message{Severity: "warn", Body: "x"})
	if hdr != "" {
		t.Errorf("no actions, no header: %q", hdr)
	}
	for in, want := range map[string]string{"a,b;c": "a b c", "it's \"x\"": "it s x", "line\nbreak": "line break", "Déployer": "Dployer", "  spaced   out ": "spaced out"} {
		if got := actionLabel(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestMattermostRendersEachActionAsAnInteractiveButton(t *testing.T) {
	var body mmPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = mmPayload{}
		json.Unmarshal(b, &body)
	}))
	defer srv.Close()
	acts := []RenderedAction{{Action: Action{Label: "Take over"}, Token: "pay.sig", BaseURL: "http://100.64.0.7:8421/"}, {Action: Action{Label: "Keep"}, Token: "p2.s2", BaseURL: "http://h:1"}}
	if err := (&MattermostAdapter{Buttons: true}).Send(context.Background(), srv.URL, "hookid1234567", Message{Severity: "warn", Title: "t", Body: "x", Rendered: acts}); err != nil {
		t.Fatal(err)
	}
	a := body.Attachments[0].Actions
	if len(a) != 2 || a[0].ID != "act1" || a[0].Name != "Take over" || a[0].Integration.URL != "http://100.64.0.7:8421/v1/act/mattermost" || a[0].Integration.Context["token"] != "pay.sig" ||
		a[1].ID != "act2" || a[1].Integration.Context["token"] != "p2.s2" {
		t.Errorf("%+v", a)
	}
	(&MattermostAdapter{}).Send(context.Background(), srv.URL, "hookid1234567", Message{Severity: "warn", Body: "x"})
	if len(body.Attachments[0].Actions) != 0 {
		t.Error("no actions, no buttons")
	}
}

func TestMQTTCarriesActionsAsLinksInTextAndAsDataInJSON(t *testing.T) {
	acts := []RenderedAction{{Action: Action{Label: "Take over", Op: "failover.takeover", Target: "atlas", Args: map[string]string{"unit": "ha"}}, Token: "pay.sig",
		BaseURL: "http://100.64.0.7:8421", Confirm: "http://100.64.0.7:8421/v1/act/confirm?token=pay.sig"}}
	b := newBroker(t)
	if err := (&MQTTAdapter{Topic: "t"}).Send(context.Background(), b.endpoint(), "", Message{Severity: "warn", Title: "T", Body: "B", Rendered: acts}); err != nil {
		t.Fatal(err)
	}
	if got := string(b.pubs[0].payload); got != "T: B\nTake over: http://100.64.0.7:8421/v1/act/confirm?token=pay.sig" {
		t.Errorf("plain text has no buttons, so a link to the page that asks first: %q", got)
	}
	if err := (&MQTTAdapter{Topic: "t", Payload: manifest.PayloadJSON}).Send(context.Background(), b.endpoint(), "", Message{Severity: "warn", Body: "B", Rendered: acts}); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Actions []mqttAction `json:"actions"`
	}
	if err := json.Unmarshal(b.pubs[1].payload, &doc); err != nil || len(doc.Actions) != 1 {
		t.Fatalf("%v %s", err, b.pubs[1].payload)
	}
	a := doc.Actions[0]
	if a.Label != "Take over" || a.Op != "failover.takeover" || a.Target != "atlas" || a.Args["unit"] != "ha" || a.URL != "http://100.64.0.7:8421/v1/act" || a.Token != "pay.sig" || !strings.Contains(a.Confirm, "/v1/act/confirm?token=") {
		t.Errorf("%+v", a)
	}
}

func TestTheSecretsFileHasNoActionKey(t *testing.T) {
	p := t.TempDir() + "/s.yaml"
	if err := writeSecret(p, "action_key: 0123456789abcdef0123456789abcdef\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecrets(p); err == nil || !strings.Contains(err.Error(), "action_key") || strings.Contains(err.Error(), "0123456789abcdef") {
		t.Errorf("buttons are signed with the host key, a shared key is refused (without its value): %v", err)
	}
}

func TestAnEventIsBoundedAndCarriesNoActions(t *testing.T) {
	r := actionRig(t)
	long := strings.Repeat("x", maxDataValue+1)
	many := map[string]string{}
	for i := 0; i <= maxEventData; i++ {
		many[fmt.Sprint("k", i)] = "v"
	}
	for name, m := range map[string]Message{
		"data without an event": {Body: "x", Data: map[string]string{"a": "b"}},
		"an upper-case name":    {Body: "x", Event: "Failover.status"},
		"an empty word":         {Body: "x", Event: "failover..status"},
		"a long name":           {Body: "x", Event: strings.Repeat("a", maxEvent+1)},
		"an event with buttons": {Body: "x", Event: "failover.status", Actions: []Action{take()}},
		"too many fields":       {Body: "x", Event: "e", Data: many},
		"a long value":          {Body: "x", Event: "e", Data: map[string]string{"a": long}},
		"an empty field name":   {Body: "x", Event: "e", Data: map[string]string{"": "v"}},
	} {
		if _, err := r.e.Send(context.Background(), m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if rc := r.send(Message{Body: "x", Event: "failover.status", Data: map[string]string{"state": "held"}}); rc.Status != state.NotifyDelivered {
		t.Errorf("%+v", rc)
	}
}

func TestAQueuedEventIsSentAsAnEvent(t *testing.T) {
	r := actionRig(t)
	r.sink.Fail("*", errors.New("down"))
	if rc := r.send(Message{Body: "x", Event: "failover.status", Data: map[string]string{"state": "held"}}); rc.Status != state.NotifyQueued {
		t.Fatal(rc)
	}
	r.sink.Fail("*", nil)
	r.now = r.now.Add(20 * time.Minute)
	if n := r.drain(); n != 1 {
		t.Fatalf("%d", n)
	}
	if m := r.sink.Deliveries()[0].Message; m.Event != "failover.status" || m.Data["state"] != "held" {
		t.Errorf("the outbox kept the event: %+v", m)
	}
}
