// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package netprobe

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/mqttc"
)

type pub struct {
	topic, payload string
	retain         bool
}

// broker is a fake MQTT broker that records the CONNECTs and PUBLISHes it is sent, and refuses connections while refuse is set.
type broker struct {
	ln      net.Listener
	mu      sync.Mutex
	refuse  bool
	clients []string
	wills   []string
	pubs    []pub
	conns   []net.Conn
}

func newBroker(t *testing.T) *broker {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &broker{ln: ln}
	t.Cleanup(func() { ln.Close(); b.drop() })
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

func (b *broker) endpoint() string { return "mqtt://" + b.ln.Addr().String() }

// drop cuts every connection, as a broker restart would.
func (b *broker) drop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.conns {
		c.Close()
	}
	b.conns = nil
}

func (b *broker) snapshot() ([]string, []string, []pub) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.clients...), append([]string(nil), b.wills...), append([]pub(nil), b.pubs...)
}

func rdStr(p []byte) (string, []byte) {
	n := int(binary.BigEndian.Uint16(p))
	return string(p[2 : 2+n]), p[2+n:]
}

func (b *broker) serve(c net.Conn) {
	defer c.Close()
	typ, body, err := mqttc.Read(c)
	if err != nil || typ != mqttc.TypeConnect {
		return
	}
	_, body = rdStr(body)
	flags := body[1]
	body = body[4:]
	id, body := rdStr(body)
	var will string
	if flags&0x04 != 0 {
		var wt, wp string
		wt, body = rdStr(body)
		wp, _ = rdStr(body)
		will = wt + "=" + wp
	}
	b.mu.Lock()
	refuse := b.refuse
	if !refuse {
		b.clients = append(b.clients, id)
		b.wills = append(b.wills, will)
		b.conns = append(b.conns, c)
	}
	b.mu.Unlock()
	if refuse {
		c.Write([]byte{0x20, 2, 0, 5})
		return
	}
	c.Write([]byte{0x20, 2, 0, 0})
	for {
		// the first byte carries the flags, which mqttc.Read drops: read it by hand
		var first [1]byte
		if _, err := c.Read(first[:]); err != nil {
			return
		}
		typ, body, err := mqttc.Read(&prefixed{b: first[0], r: c})
		if err != nil {
			return
		}
		switch typ {
		case mqttc.TypePublish:
			topic, rest := rdStr(body)
			b.mu.Lock()
			b.pubs = append(b.pubs, pub{topic: topic, payload: string(rest[2:]), retain: first[0]&1 == 1})
			b.mu.Unlock()
			c.Write([]byte{0x40, 2, rest[0], rest[1]})
		case mqttc.TypePingreq:
			c.Write([]byte{0xD0, 0})
		case 14: // DISCONNECT
			return
		}
	}
}

// prefixed puts back the first byte read by hand.
type prefixed struct {
	b    byte
	done bool
	r    net.Conn
}

func (p *prefixed) Read(q []byte) (int, error) {
	if !p.done && len(q) > 0 {
		p.done = true
		q[0] = p.b
		return 1, nil
	}
	return p.r.Read(q)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func has(pubs []pub, topic, payload string) bool {
	for _, p := range pubs {
		if p.topic == topic && p.payload == payload && p.retain {
			return true
		}
	}
	return false
}

func TestPublisherPresenceAndMeasurements(t *testing.T) {
	b := newBroker(t)
	p := &Publisher{Endpoints: []string{b.endpoint()}, User: "u", Password: "pw", ClientID: "hermes-h-net", Prefix: "rootiest/hosts/h", KeepAlive: 2 * time.Second}
	p.Update([]byte(`{"n":1}`)) // a measurement taken before the connection is published once it is up
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	waitFor(t, "the first measurement", func() bool { _, _, ps := b.snapshot(); return has(ps, "rootiest/hosts/h/net", `{"n":1}`) })
	clients, wills, pubs := b.snapshot()
	if clients[0] != "hermes-h-net" || wills[0] != "rootiest/hosts/h/status=offline" || !has(pubs, "rootiest/hosts/h/status", StatusOnline) {
		t.Errorf("clients %v wills %v pubs %v", clients, wills, pubs)
	}
	p.Update([]byte(`{"n":2}`))
	waitFor(t, "the second measurement", func() bool { _, _, ps := b.snapshot(); return has(ps, "rootiest/hosts/h/net", `{"n":2}`) })

	// a dropped connection is made again, and says online again
	b.drop()
	waitFor(t, "the reconnect", func() bool { c, _, _ := b.snapshot(); return len(c) == 2 })
	waitFor(t, "online again", func() bool {
		_, _, ps := b.snapshot()
		n := 0
		for _, x := range ps {
			if x.topic == "rootiest/hosts/h/status" && x.payload == StatusOnline {
				n++
			}
		}
		return n == 2
	})
	cancel()
	<-done
	_, _, pubs = b.snapshot()
	if last := pubs[len(pubs)-1]; last.topic != "rootiest/hosts/h/status" || last.payload != StatusStopped || !last.retain {
		t.Errorf("a clean stop says stopped, retained: %+v", last)
	}
}

func TestPublisherFallsBackAndReturnsToTheFirstBroker(t *testing.T) {
	first, second := newBroker(t), newBroker(t)
	first.mu.Lock()
	first.refuse = true
	first.mu.Unlock()
	var logs []string
	var lmu sync.Mutex
	p := &Publisher{Endpoints: []string{first.endpoint(), second.endpoint()}, ClientID: "c", Prefix: "p", KeepAlive: 2 * time.Second, Prefer: 50 * time.Millisecond,
		Logf: func(f string, a ...any) { lmu.Lock(); logs = append(logs, fmt.Sprintf(f, a...)); lmu.Unlock() }}
	p.Update([]byte("m"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	waitFor(t, "the second broker", func() bool { _, _, ps := second.snapshot(); return has(ps, "p/net", "m") })
	first.mu.Lock()
	first.refuse = false
	first.mu.Unlock()
	waitFor(t, "the first broker again", func() bool {
		_, _, ps := first.snapshot()
		return has(ps, "p/net", "m") && has(ps, "p/status", StatusOnline)
	})
	// the second broker is left holding nothing retained
	waitFor(t, "the second broker cleared", func() bool { _, _, ps := second.snapshot(); return has(ps, "p/net", "") && has(ps, "p/status", "") })
	lmu.Lock()
	defer lmu.Unlock()
	if !strings.Contains(strings.Join(logs, "\n"), "back on") {
		t.Errorf("logs %v", logs)
	}
}
