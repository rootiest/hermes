// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// peerHost is another host's engine behind a handler that does what POST /v1/notify does, listening on a loopback address of its own.
type peerHost struct {
	name  string
	r     *rig
	ln    net.Listener
	mu    sync.Mutex
	asked []Message
	slow  time.Duration
}

// newPeers starts peers on 127.0.0.2, 127.0.0.3, ... all on one port, because relay uses one API port for every host.
func newPeers(t *testing.T, names ...string) (peers []*peerHost, port int) {
	t.Helper()
	first, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skip("no loopback aliases here:", err)
	}
	port = first.Addr().(*net.TCPAddr).Port
	lns := []net.Listener{first}
	for i := 1; i < len(names); i++ {
		ln, err := net.Listen("tcp", "127.0.0."+strconv.Itoa(i+2)+":"+strconv.Itoa(port))
		if err != nil {
			t.Skip("no loopback aliases here:", err)
		}
		lns = append(lns, ln)
	}
	for i, name := range names {
		r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://"+name)}, nil)
		r.e.Self = name
		r.e.Relay = false // a peer never relays what it is asked to send
		p := &peerHost{name: name, r: r, ln: lns[i]}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v1/notify", p.handle)
		srv := &http.Server{Handler: mux}
		go srv.Serve(p.ln)
		t.Cleanup(func() { srv.Close() })
		peers = append(peers, p)
	}
	return peers, port
}

func (p *peerHost) addr() string { return p.ln.Addr().(*net.TCPAddr).IP.String() }

func (p *peerHost) handle(w http.ResponseWriter, req *http.Request) {
	var m Message
	if err := json.NewDecoder(req.Body).Decode(&m); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	p.mu.Lock()
	p.asked = append(p.asked, m)
	slow := p.slow
	p.mu.Unlock()
	rc, err := p.r.e.Send(context.WithoutCancel(req.Context()), m)
	time.Sleep(slow)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	code := 200
	if rc.Status == state.NotifyFailed {
		code = 502
	}
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(rc)
}

func (p *peerHost) asks() []Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Message(nil), p.asked...)
}

// relayRig is the host under test with the given peers in its manifest.
func relayRig(t *testing.T, peers []*peerHost, port int) *rig {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://x")}, nil)
	for _, p := range peers {
		r.e.Manifest.Hosts[p.name] = manifest.Host{Tailnet: p.addr()}
	}
	r.e.APIPort, r.e.Relay, r.e.RelayTimeout = port, true, time.Second
	r.sink.Fail("*", errors.New("network is unreachable"))
	return r
}

func TestWhenNoNotifierOfHereTakesItAnotherHostIsAsked(t *testing.T) {
	peers, port := newPeers(t, "p1", "p2")
	r := relayRig(t, peers, port)
	rc := r.send(Message{Severity: "critical", Source: "h1/failover", Key: "k", Title: "down", Body: "x"})
	if rc.Status != state.NotifyDelivered || rc.Error != "" {
		t.Fatalf("%+v", rc)
	}
	asks := peers[0].asks()
	if len(asks) != 1 || !asks[0].Relay || asks[0].Source != "h1/failover" || asks[0].Severity != "critical" || asks[0].Title != "down" || !strings.HasPrefix(asks[0].ID, "h1-") || len(peers[1].asks()) != 0 {
		t.Fatalf("the first host that takes it is the only one asked, as a relay with the origin's id: %+v", asks)
	}
	if got := peers[0].r.sink.Deliveries(); len(got) != 1 || got[0].Message.ID != asks[0].ID {
		t.Errorf("the peer sent it: %+v", got)
	}
	row := r.row(rc.ID)
	if row.Status != state.NotifyDelivered || row.OriginID != asks[0].ID || len(row.Attempts) != 2 || row.Attempts[0].OK || row.Attempts[1].Notifier != "relay:p1" || !row.Attempts[1].OK {
		t.Errorf("the log has both attempts: %+v", row)
	}
	if len(r.queued()) != 0 {
		t.Error("nothing is kept once a host has it")
	}
}

func TestARelayGoesOnToTheNextHostWhenOneCannotSendEither(t *testing.T) {
	peers, port := newPeers(t, "p1", "p2")
	peers[0].r.sink.Fail("*", errors.New("p1 is cut off too"))
	r := relayRig(t, peers, port)
	rc := r.send(Message{Body: "x"})
	if rc.Status != state.NotifyDelivered || len(rc.Attempts) != 3 || rc.Attempts[1].OK || !strings.Contains(rc.Attempts[1].Error, "failed") || !rc.Attempts[2].OK {
		t.Fatalf("%+v", rc)
	}
	if len(peers[1].r.sink.Deliveries()) != 1 {
		t.Error("p2 sent it")
	}
	// the host that could not send it does not keep a copy of what it failed to send
	if all, _ := peers[0].r.db.Notifications(context.Background(), 10); len(all) != 0 {
		t.Errorf("a relayed message that fails is not logged on the receiver: %+v", all)
	}
}

func TestIfNoHostCanSendItTheAskingHostKeepsItAndNobodyElseDoes(t *testing.T) {
	peers, port := newPeers(t, "p1", "p2")
	for _, p := range peers {
		p.r.sink.Fail("*", errors.New("down"))
	}
	r := relayRig(t, peers, port)
	rc := r.send(Message{Body: "x"})
	if rc.Status != state.NotifyQueued || !strings.Contains(rc.Error, "relay: p2:") || len(rc.Attempts) != 3 {
		t.Fatalf("%+v", rc)
	}
	for _, p := range peers {
		if all, _ := p.r.db.Notifications(context.Background(), 10); len(all) != 0 {
			t.Errorf("%s keeps nothing: %+v", p.name, all)
		}
	}
	if len(r.queued()) != 1 {
		t.Errorf("the host that was asked to send it owns it: %d queued", len(r.queued()))
	}
}

func TestRelayCanBeSwitchedOffAndAnUnreachableHostIsJustAnError(t *testing.T) {
	peers, port := newPeers(t, "p1")
	r := relayRig(t, peers, port)
	r.e.Relay = false
	if rc := r.send(Message{Body: "x"}); rc.Status != state.NotifyQueued || len(peers[0].asks()) != 0 || len(rc.Attempts) != 1 {
		t.Errorf("relay off: %+v", rc)
	}
	r.e.Relay = true
	peers[0].ln.Close()
	rc := r.send(Message{Body: "y"})
	if rc.Status != state.NotifyQueued || !strings.Contains(rc.Error, "relay: p1:") {
		t.Errorf("unreachable: %+v", rc)
	}
}

func TestAskingAHostIsBoundedByTheRelayTimeout(t *testing.T) {
	peers, port := newPeers(t, "p1", "p2", "p3")
	for _, p := range peers {
		p.slow = 3 * time.Second
	}
	r := relayRig(t, peers, port)
	r.e.RelayTimeout, r.e.Timeout = 100*time.Millisecond, 10*time.Second
	start := time.Now()
	rc := r.send(Message{Body: "x"})
	if took := time.Since(start); took > 2*time.Second || rc.Status != state.NotifyQueued {
		t.Errorf("three slow hosts cost %v, not 3 x their delay: %+v", took, rc)
	}
}

// The sender gives up on a slow host that goes on to send the message. The retry carries the same id, so the host answers it is already done.
func TestARelayThatTimedOutIsNotSentTwice(t *testing.T) {
	peers, port := newPeers(t, "p1")
	peers[0].slow = 400 * time.Millisecond
	r := relayRig(t, peers, port)
	r.e.RelayTimeout = 100 * time.Millisecond
	rc := r.send(Message{Body: "x"})
	if rc.Status != state.NotifyQueued {
		t.Fatalf("the sender gave up: %+v", rc)
	}
	time.Sleep(500 * time.Millisecond) // the host finishes and has sent it
	r.e.RelayTimeout = time.Second
	r.now = r.now.Add(time.Minute)
	if n := r.drain(); n != 1 {
		t.Fatalf("the retry is answered: %d", n)
	}
	if n := len(peers[0].r.sink.Deliveries()); n != 1 {
		t.Errorf("sent %d times", n)
	}
	if got := r.row(rc.ID); got.Status != state.NotifyDelivered {
		t.Errorf("%+v", got)
	}
}

func TestAHostThatJustSentTheSameThingCountsAsHavingIt(t *testing.T) {
	peers, port := newPeers(t, "p1")
	peers[0].r.send(Message{Key: "k", Severity: "warn", Body: "already"})
	r := relayRig(t, peers, port)
	rc := r.send(Message{Key: "k", Severity: "warn", Body: "same"})
	if rc.Status != state.NotifyDelivered || len(peers[0].r.sink.Deliveries()) != 1 {
		t.Errorf("a suppressed duplicate at the peer is a message the owner already has: %+v", rc)
	}
	// the peer keeps a row saying it saw the relay and suppressed it, and of what: cheap (the sender stops at "suppressed") and the answer to "why did the
	// owner not get that one"
	rows, _ := peers[0].r.db.Notifications(context.Background(), 10)
	if len(rows) != 2 || rows[0].Status != state.NotifySuppressed || rows[0].OriginID == "" || rows[1].Status != state.NotifyDelivered || rows[1].SuppressedCount != 1 {
		t.Errorf("the peer logs the suppressed relay and counts it on the message it matched: %+v", rows)
	}
}

func TestARelayedMessageIsSentFromHereOnlyAndNeverKept(t *testing.T) {
	peers, port := newPeers(t, "p1")
	r := relayRig(t, peers, port)
	rc := r.send(Message{Body: "x", Relay: true, ID: "origin-host-12345678"})
	if rc.Status != state.NotifyFailed || len(peers[0].asks()) != 0 || len(r.queued()) != 0 {
		t.Errorf("not passed on, not queued: %+v", rc)
	}
	if all, _ := r.db.Notifications(context.Background(), 10); len(all) != 0 {
		t.Errorf("not logged either, so a retry loop cannot fill the log: %+v", all)
	}
	// a relay that is rate limited here is not logged either
	r.e.policy.Rate = &manifest.NotifyRate{Global: "1/h"}
	r.sink.Fail("*", nil)
	r.send(Message{Body: "one"})
	before, _ := r.db.Notifications(context.Background(), 100)
	rc = r.send(Message{Body: "two", Relay: true, ID: "origin-host-87654321"})
	after, _ := r.db.Notifications(context.Background(), 100)
	if rc.Status != state.NotifyRateLimited || len(after) != len(before) {
		t.Errorf("%+v %d %d", rc, len(before), len(after))
	}
}

// The incident this slice exists to prevent: with every channel down on two hosts, one message became 256 copies on each after eight rounds, all delivered
// when a channel came back.
func TestTwoHostsWithEveryChannelDownDoNotMultiplyAMessage(t *testing.T) {
	a := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://a")}, nil)
	b := newRig(t, map[string]manifest.Notifier{"n": ntfyN("", "http://b")}, nil)
	a.e.Self, b.e.Self = "a", "b"
	var now = t0
	for _, r := range []*rig{a, b} {
		r.e.Now = func() time.Time { return now }
		r.sink.Fail("*", errors.New("down"))
		r.e.Relay, r.e.RelayTimeout = true, time.Second
	}
	// each host's API is the real behaviour: a relay is handled by Send with Relay set
	servers := map[string]*peerHost{}
	for _, r := range []*rig{a, b} {
		p := &peerHost{name: r.e.Self, r: r}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p.ln = ln
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v1/notify", p.handle)
		srv := &http.Server{Handler: mux}
		go srv.Serve(ln)
		t.Cleanup(func() { srv.Close() })
		servers[r.e.Self] = p
	}
	port := func(p *peerHost) int { return p.ln.Addr().(*net.TCPAddr).Port }
	delete(a.e.Manifest.Hosts, "h1") // the rig's own host is not one of these two
	delete(b.e.Manifest.Hosts, "h1")
	a.e.Manifest.Hosts["b"], b.e.Manifest.Hosts["a"] = manifest.Host{Tailnet: "127.0.0.1"}, manifest.Host{Tailnet: "127.0.0.1"}
	a.e.APIPort, b.e.APIPort = port(servers["b"]), port(servers["a"])
	// the engines relay to each other, so a's own handler must not relay again: Relay is a property of the message, not of the engine, and that is the point

	first := a.send(Message{Title: "disk full", Body: "one alert", Severity: "critical"})
	if first.Status != state.NotifyQueued {
		t.Fatalf("%+v", first)
	}
	for round := 0; round < 12; round++ {
		now = now.Add(10 * time.Minute)
		a.drain()
		b.drain()
		if n := len(a.queued()); n != 1 {
			t.Fatalf("round %d: a holds %d queued messages", round+1, n)
		}
		if all, _ := b.db.Notifications(context.Background(), 1000); len(all) != 0 {
			t.Fatalf("round %d: b holds %d messages for what it was asked to relay", round+1, len(all))
		}
	}
	// a channel comes back on b: the message is delivered, once, and stays delivered
	b.sink.Fail("*", nil)
	now = now.Add(10 * time.Minute)
	a.drain()
	b.drain()
	now = now.Add(10 * time.Minute)
	a.drain()
	b.drain()
	if got := len(a.sink.Deliveries()) + len(b.sink.Deliveries()); got != 1 || len(a.queued()) != 0 {
		t.Errorf("delivered %d times, %d still queued", got, len(a.queued()))
	}
}

func TestWhyAHostRefusedIsInTheAttemptsError(t *testing.T) {
	peers, port := newPeers(t, "p1")
	peers[0].ln.Close()
	// a host whose API answers 403 (it does not know this caller) with a plain text body
	ln, err := net.Listen("tcp", peers[0].addr()+":"+strconv.Itoa(port))
	if err != nil {
		t.Skip(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "not allowed", 403) })}
	go srv.Serve(ln)
	defer srv.Close()
	r := relayRig(t, peers, port)
	rc := r.send(Message{Body: "x"})
	if rc.Status != state.NotifyQueued || !strings.Contains(rc.Error, "HTTP 403: not allowed") {
		t.Errorf("%+v", rc)
	}
}
