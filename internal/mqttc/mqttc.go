// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package mqttc speaks the few MQTT 3.1.1 packets Hermes needs (CONNECT with an optional will, PUBLISH at QoS 1, PINGREQ, DISCONNECT), so that a
// notification of a few hundred bytes or a presence topic does not take a dependency. It never subscribes: what a broker sends back is CONNACK, PUBACK and
// PINGRESP only. Brokers here run on the tailnet without TLS.
package mqttc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MaxPayload is the largest message accepted, and half the largest packet read.
const MaxPayload = 64 << 10

// Packet types (the high nibble of the first byte).
const (
	TypeConnect  = 1
	TypeConnack  = 2
	TypePublish  = 3
	TypePuback   = 4
	TypePingreq  = 12
	TypePingresp = 13
)

// Will is the message the broker publishes for the client when the connection drops without a DISCONNECT (MQTT's last will). It is sent at QoS 1.
type Will struct {
	Topic   string
	Payload []byte
	Retain  bool
}

// ConnectOptions are what CONNECT carries. The session is always clean: nothing is subscribed and nothing must wait for this client.
type ConnectOptions struct {
	ClientID  string
	User      string
	Password  string // sent only with a user
	KeepAlive uint16 // seconds; the broker drops the connection after one and a half of these without a packet
	Will      *Will
}

func putString(b *bytes.Buffer, s string) {
	_ = binary.Write(b, binary.BigEndian, uint16(len(s)))
	b.WriteString(s)
}

// Packet frames a packet: the first byte, the remaining length (1 to 4 bytes, 7 bits each) and the body.
func Packet(first byte, body []byte) []byte {
	var out bytes.Buffer
	out.WriteByte(first)
	for n := len(body); ; {
		d := byte(n % 128)
		n /= 128
		if n > 0 {
			d |= 0x80
		}
		out.WriteByte(d)
		if n == 0 {
			break
		}
	}
	out.Write(body)
	return out.Bytes()
}

// Read reads one packet: its type (the high nibble of the first byte) and its body.
func Read(r io.Reader) (typ int, body []byte, err error) {
	var first [1]byte
	if _, err = io.ReadFull(r, first[:]); err != nil {
		return 0, nil, err
	}
	n, mult := 0, 1
	for i := 0; ; i++ {
		var d [1]byte
		if _, err = io.ReadFull(r, d[:]); err != nil {
			return 0, nil, err
		}
		n += int(d[0]&0x7f) * mult
		if d[0]&0x80 == 0 {
			break
		}
		if i == 3 {
			return 0, nil, errors.New("a packet with a bad length")
		}
		mult *= 128
	}
	if n > MaxPayload*2 {
		return 0, nil, errors.New("a packet that is too long")
	}
	body = make([]byte, n)
	if _, err = io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	return int(first[0] >> 4), body, nil
}

// Connect sends CONNECT and waits for the broker's CONNACK.
func Connect(rw io.ReadWriter, o ConnectOptions) error {
	var b bytes.Buffer
	putString(&b, "MQTT")
	b.WriteByte(4) // protocol level 4: MQTT 3.1.1
	flags := byte(0x02)
	if o.Will != nil {
		flags |= 0x04 | 0x08 // will, QoS 1
		if o.Will.Retain {
			flags |= 0x20
		}
	}
	if o.User != "" {
		flags |= 0x80
		if o.Password != "" {
			flags |= 0x40
		}
	}
	b.WriteByte(flags)
	_ = binary.Write(&b, binary.BigEndian, o.KeepAlive)
	putString(&b, o.ClientID)
	if o.Will != nil {
		putString(&b, o.Will.Topic)
		_ = binary.Write(&b, binary.BigEndian, uint16(len(o.Will.Payload)))
		b.Write(o.Will.Payload)
	}
	if o.User != "" {
		putString(&b, o.User)
		if o.Password != "" {
			putString(&b, o.Password)
		}
	}
	if _, err := rw.Write(Packet(TypeConnect<<4, b.Bytes())); err != nil {
		return err
	}
	typ, body, err := Read(rw)
	if err != nil {
		return fmt.Errorf("waiting for the broker's answer to CONNECT: %w", err)
	}
	if typ != TypeConnack || len(body) != 2 {
		return fmt.Errorf("the broker answered CONNECT with packet type %d", typ)
	}
	if body[1] != 0 {
		return fmt.Errorf("the broker refused the connection: %s", connackReason(body[1]))
	}
	return nil
}

func connackReason(code byte) string {
	switch code {
	case 1:
		return "unacceptable protocol version"
	case 2:
		return "client id rejected"
	case 3:
		return "server unavailable"
	case 4:
		return "bad user name or password"
	case 5:
		return "not authorized"
	}
	return fmt.Sprintf("code %d", code)
}

// Publish sends payload to topic at QoS 1 with packet id id and waits for the broker's PUBACK. Packets are exchanged one at a time (Ping waits for its
// answer too), so anything else in its place is an error.
func Publish(rw io.ReadWriter, topic string, payload []byte, id uint16, retain bool) error {
	var b bytes.Buffer
	putString(&b, topic)
	_ = binary.Write(&b, binary.BigEndian, id)
	b.Write(payload)
	first := byte(TypePublish<<4 | 0x02) // QoS 1
	if retain {
		first |= 0x01
	}
	if _, err := rw.Write(Packet(first, b.Bytes())); err != nil {
		return err
	}
	typ, body, err := Read(rw)
	if err != nil {
		return fmt.Errorf("waiting for the broker to acknowledge the message: %w", err)
	}
	if typ != TypePuback || len(body) != 2 {
		return fmt.Errorf("the broker answered PUBLISH with packet type %d", typ)
	}
	if got := binary.BigEndian.Uint16(body); got != id {
		return fmt.Errorf("the broker acknowledged packet %d, not %d", got, id)
	}
	return nil
}

// Ping sends PINGREQ and waits for PINGRESP: what keeps an idle connection open, and proves the broker still answers.
func Ping(rw io.ReadWriter) error {
	if _, err := rw.Write([]byte{TypePingreq << 4, 0}); err != nil {
		return err
	}
	typ, _, err := Read(rw)
	if err != nil {
		return fmt.Errorf("waiting for the broker's answer to PINGREQ: %w", err)
	}
	if typ != TypePingresp {
		return fmt.Errorf("the broker answered PINGREQ with packet type %d", typ)
	}
	return nil
}

// Disconnect ends the connection cleanly: the broker drops the will.
func Disconnect(w io.Writer) error {
	_, err := w.Write([]byte{0xE0, 0x00})
	return err
}
