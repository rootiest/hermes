// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package mqttc

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func TestPacketFraming(t *testing.T) {
	for n, want := range map[int][]byte{0: {0}, 127: {0x7f}, 128: {0x80, 0x01}, 16383: {0xff, 0x7f}, 16384: {0x80, 0x80, 0x01}} {
		got := Packet(0x30, make([]byte, n))
		if got[0] != 0x30 || string(got[1:1+len(want)]) != string(want) || len(got) != 1+len(want)+n {
			t.Errorf("remaining length %d: % x", n, got[:1+len(want)])
		}
	}
	// a length that never ends is refused
	if _, _, err := Read(strings.NewReader("\x20\xff\xff\xff\xff\x01")); err == nil || !strings.Contains(err.Error(), "bad length") {
		t.Errorf("a five-byte length: %v", err)
	}
	if _, _, err := Read(strings.NewReader("\x20\xff\xff\xff\x7f")); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("a four-byte length that is huge: %v", err)
	}
}

// rw is a connection whose broker side is canned: what the client writes is kept, what it reads is the canned answer.
type rw struct {
	in  *bytes.Reader
	out bytes.Buffer
}

func (c *rw) Read(p []byte) (int, error)  { return c.in.Read(p) }
func (c *rw) Write(p []byte) (int, error) { return c.out.Write(p) }

func str(p []byte) (string, []byte) {
	n := int(binary.BigEndian.Uint16(p))
	return string(p[2 : 2+n]), p[2+n:]
}

func TestConnectCarriesTheWillRetainedAtQoS1(t *testing.T) {
	c := &rw{in: bytes.NewReader([]byte{0x20, 2, 0, 0})}
	err := Connect(c, ConnectOptions{ClientID: "id", User: "u", Password: "pw", KeepAlive: 60, Will: &Will{Topic: "h/status", Payload: []byte("offline"), Retain: true}})
	if err != nil {
		t.Fatal(err)
	}
	typ, body, err := Read(bytes.NewReader(c.out.Bytes()))
	if err != nil || typ != TypeConnect {
		t.Fatalf("type %d: %v", typ, err)
	}
	_, body = str(body)
	if flags := body[1]; flags != 0x80|0x40|0x20|0x08|0x04|0x02 {
		t.Errorf("flags %08b", flags)
	}
	if ka := binary.BigEndian.Uint16(body[2:]); ka != 60 {
		t.Errorf("keep alive %d", ka)
	}
	body = body[4:]
	var id, topic, payload, user, pw string
	id, body = str(body)
	topic, body = str(body)
	payload, body = str(body)
	user, body = str(body)
	pw, _ = str(body)
	if id != "id" || topic != "h/status" || payload != "offline" || user != "u" || pw != "pw" {
		t.Errorf("got %q %q %q %q %q", id, topic, payload, user, pw)
	}
}

func TestPublishRetainedAndPing(t *testing.T) {
	c := &rw{in: bytes.NewReader([]byte{0x40, 2, 0, 7, 0xD0, 0})}
	if err := Publish(c, "t", []byte("x"), 7, true); err != nil {
		t.Fatal(err)
	}
	if first := c.out.Bytes()[0]; first != 0x33 {
		t.Errorf("first byte %#x, want PUBLISH QoS 1 retained", first)
	}
	if err := Ping(c); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(c.out.Bytes(), []byte{0xC0, 0}) {
		t.Errorf("no PINGREQ: % x", c.out.Bytes())
	}
	// anything but PINGRESP answering a PINGREQ is refused
	if err := Ping(&rw{in: bytes.NewReader([]byte{0x40, 2, 0, 1})}); err == nil {
		t.Error("a PUBACK answered the ping")
	}
}
