// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// fakeBroker is a tiny MQTT 3.1.1 broker: it parses what a client sends and answers as configured.
type fakeBroker struct {
	t        *testing.T
	ln       net.Listener
	mu       sync.Mutex
	connects []connectPkt
	pubs     []publishPkt
	connack  byte          // return code
	noPuback bool          // never acknowledge
	badID    bool          // acknowledge the wrong packet id
	hangup   bool          // close after CONNECT
	wrongAck bool          // answer CONNECT with a PUBACK
	wrongPub bool          // answer PUBLISH with a PINGRESP
	delay    time.Duration // before acknowledging
}

type connectPkt struct {
	proto, clientID, user, pass string
	level, flags                byte
}

type publishPkt struct {
	topic   string
	id      uint16
	payload []byte
	first   byte
}

func newBroker(t *testing.T) *fakeBroker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &fakeBroker{t: t, ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go b.serve(c)
		}
	}()
	return b
}

func (b *fakeBroker) endpoint() string { return "mqtt://" + b.ln.Addr().String() }

func readStr(p []byte) (string, []byte) {
	n := int(binary.BigEndian.Uint16(p))
	return string(p[2 : 2+n]), p[2+n:]
}

func (b *fakeBroker) serve(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	typ, body, err := mqttRead(c)
	if err != nil || typ != 1 {
		return
	}
	var cp connectPkt
	cp.proto, body = readStr(body)
	cp.level, cp.flags = body[0], body[1]
	body = body[4:] // level, flags, keep alive
	cp.clientID, body = readStr(body)
	if cp.flags&0x80 != 0 {
		cp.user, body = readStr(body)
	}
	if cp.flags&0x40 != 0 {
		cp.pass, _ = readStr(body)
	}
	b.mu.Lock()
	b.connects = append(b.connects, cp)
	code, hang, wrong := b.connack, b.hangup, b.wrongAck
	b.mu.Unlock()
	if hang {
		return
	}
	if wrong {
		c.Write([]byte{0x40, 0x02, 0, 1})
		return
	}
	c.Write([]byte{0x20, 0x02, 0x00, code})
	if code != 0 {
		return
	}
	// read the PUBLISH by hand: the first byte carries the flags
	var first [1]byte
	if _, err := io.ReadFull(c, first[:]); err != nil {
		return
	}
	n, mult := 0, 1
	for {
		var d [1]byte
		if _, err := io.ReadFull(c, d[:]); err != nil {
			return
		}
		n += int(d[0]&0x7f) * mult
		if d[0]&0x80 == 0 {
			break
		}
		mult *= 128
	}
	body = make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return
	}
	var pp publishPkt
	pp.first = first[0]
	pp.topic, body = readStr(body)
	pp.id = binary.BigEndian.Uint16(body)
	pp.payload = body[2:]
	b.mu.Lock()
	b.pubs = append(b.pubs, pp)
	noAck, bad, delay := b.noPuback, b.badID, b.delay
	b.mu.Unlock()
	time.Sleep(delay)
	if noAck {
		time.Sleep(3 * time.Second)
		return
	}
	if b.wrongPub {
		c.Write([]byte{0xD0, 0x00})
		return
	}
	id := pp.id
	if bad {
		id++
	}
	ack := []byte{0x40, 0x02, 0, 0}
	binary.BigEndian.PutUint16(ack[2:], id)
	c.Write(ack)
	io.Copy(io.Discard, c) // the DISCONNECT
}

func TestMQTTPublishesAtQoS1WithTheBrokerUser(t *testing.T) {
	b := newBroker(t)
	a := &MQTTAdapter{Topic: "rootiest/failover/alert", User: "alerts", Self: "racknerd-2"}
	err := a.Send(context.Background(), b.endpoint(), "s3cret-pass", Message{Severity: "warn", Title: "livesync", Body: "the sync is behind"})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.connects) != 1 || len(b.pubs) != 1 {
		t.Fatalf("connects %d publishes %d", len(b.connects), len(b.pubs))
	}
	c, p := b.connects[0], b.pubs[0]
	if c.proto != "MQTT" || c.level != 4 || c.flags != 0xC2 || c.clientID != "hermes-racknerd-2" || c.user != "alerts" || c.pass != "s3cret-pass" {
		t.Errorf("CONNECT: %+v (clean session, user and password flags, MQTT 3.1.1)", c)
	}
	if p.first != 0x32 || p.topic != "rootiest/failover/alert" || p.id != 1 || string(p.payload) != "livesync: the sync is behind" {
		t.Errorf("PUBLISH: %+v %q (QoS 1, not retained, the text the bash alerts send)", p, p.payload)
	}
}

func TestMQTTWithoutCredentialsAndTheTextForms(t *testing.T) {
	b := newBroker(t)
	a := &MQTTAdapter{Topic: "t"}
	for body, want := range map[string]string{"x": "x"} {
		if err := a.Send(context.Background(), b.endpoint(), "", Message{Severity: "info", Body: body}); err != nil {
			t.Fatal(err)
		}
		if got := string(b.pubs[len(b.pubs)-1].payload); got != want {
			t.Errorf("%q", got)
		}
	}
	if b.connects[0].flags != 0x02 || b.connects[0].clientID != "hermes" {
		t.Errorf("anonymous: %+v", b.connects[0])
	}
	a.Send(context.Background(), b.endpoint(), "", Message{Severity: "info", Title: "only a title"})
	if got := string(b.pubs[len(b.pubs)-1].payload); got != "only a title" {
		t.Errorf("%q", got)
	}
	// a user without a password sets only the user flag
	(&MQTTAdapter{Topic: "t", User: "u"}).Send(context.Background(), b.endpoint(), "", Message{Severity: "info", Body: "x"})
	if f := b.connects[len(b.connects)-1].flags; f != 0x82 {
		t.Errorf("flags %#x", f)
	}
}

func TestMQTTJSONPayload(t *testing.T) {
	b := newBroker(t)
	a := &MQTTAdapter{Topic: "t", Payload: manifest.PayloadJSON}
	if err := a.Send(context.Background(), b.endpoint(), "", Message{Severity: "critical", Source: "h1/failover", Key: "k", Title: "T", Body: "B", Tags: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b.pubs[0].payload, &got); err != nil || got["severity"] != "critical" || got["source"] != "h1/failover" || got["message"] != "B" || got["title"] != "T" || got["id"] != "k" {
		t.Errorf("%v %v", got, err)
	}
}

func TestMQTTLongPayloadsUseAMultiByteLength(t *testing.T) {
	b := newBroker(t)
	a := &MQTTAdapter{Topic: "t"}
	for _, n := range []int{100, 200, 20000} { // under 128, over 127, over 16383 bytes
		body := strings.Repeat("x", n)
		if err := a.Send(context.Background(), b.endpoint(), "", Message{Severity: "info", Body: body}); err != nil {
			t.Fatalf("%d: %v", n, err)
		}
		if got := string(b.pubs[len(b.pubs)-1].payload); got != body {
			t.Errorf("%d: got %d bytes", n, len(got))
		}
	}
	if err := a.Send(context.Background(), b.endpoint(), "", Message{Severity: "info", Body: strings.Repeat("x", maxMQTTPayload+1)}); err == nil {
		t.Error("a payload over the bound is refused before connecting")
	}
}

func TestMQTTFailuresAreErrorsNotSilence(t *testing.T) {
	ctx := context.Background()
	msg := Message{Severity: "info", Body: "x"}
	for name, c := range map[string]struct {
		set  func(*fakeBroker)
		want string
	}{
		"bad password":    {func(b *fakeBroker) { b.connack = 4 }, "bad user name or password"},
		"not authorized":  {func(b *fakeBroker) { b.connack = 5 }, "not authorized"},
		"hung up":         {func(b *fakeBroker) { b.hangup = true }, "waiting for the broker's answer"},
		"wrong packet":    {func(b *fakeBroker) { b.wrongAck = true }, "packet type 4"},
		"wrong packet id": {func(b *fakeBroker) { b.badID = true }, "acknowledged packet 2, not 1"},
		"not a PUBACK":    {func(b *fakeBroker) { b.wrongPub = true }, "answered PUBLISH with packet type 13"},
	} {
		b := newBroker(t)
		c.set(b)
		err := (&MQTTAdapter{Topic: "t", User: "u"}).Send(ctx, b.endpoint(), "pw-value", msg)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "pw-value") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a cancelled context ends a send that is waiting for the broker, with no deadline to do it
	nb := newBroker(t)
	nb.noPuback = true
	cc, stop := context.WithCancel(ctx)
	time.AfterFunc(150*time.Millisecond, stop)
	t0 := time.Now()
	if err := (&MQTTAdapter{Topic: "t"}).Send(cc, nb.endpoint(), "", msg); err == nil || time.Since(t0) > 1500*time.Millisecond {
		t.Errorf("cancelling must end the wait: %v after %v", err, time.Since(t0))
	}
	// no acknowledgement: the send ends at the deadline, as an error
	b := newBroker(t)
	b.noPuback = true
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := (&MQTTAdapter{Topic: "t"}).Send(cctx, b.endpoint(), "", msg); err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("no PUBACK must end at the deadline with an error: %v after %v", err, time.Since(start))
	}
	// a broker that is not there
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	if err := (&MQTTAdapter{Topic: "t"}).Send(ctx, "mqtt://"+addr, "", msg); err == nil {
		t.Error("connection refused is an error")
	}
	ok := newBroker(t)
	for name, a := range map[string]*MQTTAdapter{"wildcard topic": {Topic: "a/#"}, "single-level wildcard": {Topic: "a/+/b"}, "no topic": {}} {
		if err := a.Send(ctx, ok.endpoint(), "", msg); err == nil || len(ok.connects) != 0 {
			t.Errorf("%s must be refused", name)
		}
	}
	if err := (&MQTTAdapter{Topic: "t"}).Send(ctx, "http://x:1", "", msg); err == nil || len(ok.connects) != 0 {
		t.Error("not an mqtt endpoint")
	}
}

func TestMQTTPacketFraming(t *testing.T) {
	for n, want := range map[int][]byte{0: {0}, 127: {0x7f}, 128: {0x80, 0x01}, 16383: {0xff, 0x7f}, 16384: {0x80, 0x80, 0x01}} {
		got := mqttPacket(0x30, make([]byte, n))
		if got[0] != 0x30 || string(got[1:1+len(want)]) != string(want) || len(got) != 1+len(want)+n {
			t.Errorf("remaining length %d: % x", n, got[:1+len(want)])
		}
	}
	// a length that never ends is refused
	if _, _, err := mqttRead(strings.NewReader("\x20\xff\xff\xff\xff\x01")); err == nil || !strings.Contains(err.Error(), "bad length") {
		t.Errorf("a five-byte length: %v", err)
	}
	if _, _, err := mqttRead(strings.NewReader("\x20\xff\xff\xff\x7f")); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("a four-byte length that is huge: %v", err)
	}
}

func TestAnMQTTNotifierThroughTheEngineUsesItsUserAndPasswordSecret(t *testing.T) {
	b := newBroker(t)
	db, _ := state.Open(t.TempDir() + "/s.db")
	defer db.Close()
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {Tailnet: "100.64.0.1"}},
		Notifiers: map[string]manifest.Notifier{"mqtt": {Kind: manifest.NotifierMQTT, Topic: "rootiest/failover/alert", Endpoints: []string{b.endpoint()}, User: "alerts", Secret: "broker-pass"}}}
	e, err := New(Config{Manifest: m, Self: "h1", Secrets: &Secrets{Notifiers: map[string]string{"broker-pass": "the-broker-pass"}}, Store: db})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := e.Send(context.Background(), Message{Severity: "warn", Title: "t", Body: "b"})
	if err != nil || rc.Status != state.NotifyDelivered || b.connects[0].user != "alerts" || b.connects[0].pass != "the-broker-pass" || b.connects[0].clientID != "hermes-h1" {
		t.Fatalf("%+v %v %+v", rc, err, b.connects)
	}
	b.mu.Lock()
	b.connack = 4
	b.mu.Unlock()
	rc, _ = e.Send(context.Background(), Message{Severity: "warn", Title: "t2", Body: "b"})
	if rc.Status != state.NotifyQueued || strings.Contains(rc.Error, "the-broker-pass") {
		t.Errorf("%+v", rc)
	}
}

func TestTheBrokerUserIsNamedAfterTheHostThatSends(t *testing.T) {
	b := newBroker(t)
	for _, host := range []string{"atlas", "hestia"} {
		db, _ := state.Open(t.TempDir() + "/s.db")
		m := &manifest.Manifest{Hosts: map[string]manifest.Host{host: {Tailnet: "100.64.0.1"}},
			Notifiers: map[string]manifest.Notifier{"mqtt": {Kind: manifest.NotifierMQTT, Topic: "t", Endpoints: []string{b.endpoint()}, User: "hermes-{host}", Secret: "pw"}}}
		e, err := New(Config{Manifest: m, Self: host, Secrets: &Secrets{Notifiers: map[string]string{"pw": "the-broker-pass"}}, Store: db})
		if err != nil {
			t.Fatal(err)
		}
		if rc, _ := e.Send(context.Background(), Message{Body: "x"}); rc.Status != state.NotifyDelivered {
			t.Fatalf("%s: %+v", host, rc)
		}
		db.Close()
	}
	if len(b.connects) != 2 || b.connects[0].user != "hermes-atlas" || b.connects[1].user != "hermes-hestia" || b.connects[0].pass != "the-broker-pass" {
		t.Errorf("each host connects as its own user: %+v", b.connects)
	}
}

func TestMQTTJSONSaysWhetherItIsARequestAnEventOrAnAlert(t *testing.T) {
	b := newBroker(t)
	a := &MQTTAdapter{Topic: "t", Payload: manifest.PayloadJSON}
	for _, m := range []Message{
		{Severity: "info", Body: "an alert"},
		{Severity: "info", Body: "a status", Event: "failover.status", Data: map[string]string{"state": "held", "tag": "failover/a/r1"}},
		{Severity: "critical", Key: "failover/a/r1", Body: "a request", Rendered: []RenderedAction{{Label: "Allow", Op: "failover.answer", Target: "heracles",
			BaseURL: "http://100.64.0.2:8443/", Token: "tok", Confirm: "http://100.64.0.2:8443/v1/act/confirm?token=tok"}}},
	} {
		if err := a.Send(context.Background(), b.endpoint(), "", m); err != nil {
			t.Fatal(err)
		}
	}
	var got []mqttJSON
	for _, p := range b.pubs {
		var d mqttJSON
		if err := json.Unmarshal(p.payload, &d); err != nil {
			t.Fatal(err)
		}
		got = append(got, d)
	}
	if got[0].Type != MQTTAlert || got[0].Event != "" || got[0].Actions != nil {
		t.Errorf("alert: %+v", got[0])
	}
	if got[1].Type != MQTTEvent || got[1].Event != "failover.status" || got[1].Data["state"] != "held" || got[1].Data["tag"] != "failover/a/r1" {
		t.Errorf("event: %+v", got[1])
	}
	if r := got[2]; r.Type != MQTTRequest || r.ID != "failover/a/r1" || len(r.Actions) != 1 || r.Actions[0].URL != "http://100.64.0.2:8443/v1/act" || r.Actions[0].Token != "tok" {
		t.Errorf("request: %+v", r)
	}
	// plain text has no type: the title and body, as before
	(&MQTTAdapter{Topic: "t"}).Send(context.Background(), b.endpoint(), "", Message{Severity: "info", Title: "T", Body: "a status", Event: "failover.status"})
	if p := string(b.pubs[len(b.pubs)-1].payload); p != "T: a status" {
		t.Errorf("%q", p)
	}
}
