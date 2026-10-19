// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// MQTTAdapter publishes to an MQTT 3.1.1 broker at QoS 1 and waits for the broker's acknowledgement. It speaks the few packets this needs (CONNECT, PUBLISH,
// DISCONNECT) so Hermes does not take a dependency for a message of a few hundred bytes. Brokers here run on the tailnet without TLS, as the bash alerts'
// mosquitto_pub does.
type MQTTAdapter struct {
	Topic   string
	User    string
	Payload string // manifest.PayloadText (default) or manifest.PayloadJSON
	Self    string // the host, in the client id
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)
}

const maxMQTTPayload = 64 << 10

// Send publishes m to the topic of the broker at endpoint (mqtt://host:port) with the password in secret.
func (a *MQTTAdapter) Send(ctx context.Context, endpoint, secret string, m Message) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "mqtt" || u.Host == "" {
		return errors.New("mqtt: the endpoint must be mqtt://host:port")
	}
	if a.Topic == "" || strings.ContainsAny(a.Topic, "+#") {
		return errors.New("mqtt: the topic must be a plain publish topic")
	}
	payload, err := a.payload(m)
	if err != nil {
		return err
	}
	dial := a.Dial
	if dial == nil {
		d := net.Dialer{Timeout: attemptTimeout}
		dial = d.DialContext
	}
	conn, err := dial(ctx, "tcp", u.Host)
	if err != nil {
		return fmt.Errorf("mqtt %s: %w", u.Host, err)
	}
	defer conn.Close()
	deadline := time.Now().Add(attemptTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	// a cancelled context closes the connection, which unblocks the reads below
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	clientID := "hermes-" + a.Self
	if a.Self == "" {
		clientID = "hermes"
	}
	if err := mqttConnect(conn, clientID, a.User, secret); err != nil {
		return fmt.Errorf("mqtt %s: %w", u.Host, err)
	}
	if err := mqttPublish(conn, a.Topic, payload, 1); err != nil {
		return fmt.Errorf("mqtt %s: %w", u.Host, err)
	}
	_, _ = conn.Write([]byte{0xE0, 0x00}) // DISCONNECT; the message is already acknowledged
	return nil
}

// The types of the JSON payload: a request carries buttons, an event reports something for a machine to act on, and an alert is for a person to read.
const (
	MQTTRequest = "request"
	MQTTEvent   = "event"
	MQTTAlert   = "alert"
)

type mqttJSON struct {
	Type     string            `json:"type"`
	ID       string            `json:"id,omitempty"`
	Severity string            `json:"severity"`
	Source   string            `json:"source"`
	Title    string            `json:"title,omitempty"`
	Message  string            `json:"message"`
	Tags     []string          `json:"tags,omitempty"`
	Actions  []mqttAction      `json:"actions,omitempty"`
	Event    string            `json:"event,omitempty"`
	Data     map[string]string `json:"data,omitempty"`
}

// mqttAction is a button in the JSON payload: what to run, where, and the token and link that authorise it.
type mqttAction struct {
	Label   string            `json:"label"`
	Op      string            `json:"op"`
	Target  string            `json:"target"`
	Args    map[string]string `json:"args,omitempty"`
	URL     string            `json:"url"` // POST the token here
	Token   string            `json:"token"`
	Confirm string            `json:"confirm"` // or open this, which asks first
}

// payload is the message as the broker's subscribers get it: by default the plain text the bash alerts publish to rootiest/failover/alert (the title, a
// colon, the body), or a JSON object with its type (request, event or alert), the severity and source, and the buttons or the event's fields.
func (a *MQTTAdapter) payload(m Message) ([]byte, error) {
	var b []byte
	if a.Payload == manifest.PayloadJSON {
		var err error
		doc := mqttJSON{Type: MQTTAlert, ID: m.Key, Severity: m.Severity, Source: m.Source, Title: m.Title, Message: m.Body, Tags: m.Tags, Event: m.Event, Data: m.Data}
		switch {
		case m.Event != "":
			doc.Type = MQTTEvent
		case len(m.Rendered) > 0:
			doc.Type = MQTTRequest
		}
		for _, r := range m.Rendered {
			doc.Actions = append(doc.Actions, mqttAction{Label: r.Label, Op: r.Op, Target: r.Target, Args: r.Args, URL: strings.TrimRight(r.BaseURL, "/") + "/v1/act", Token: r.Token, Confirm: r.Confirm})
		}
		if b, err = json.Marshal(doc); err != nil {
			return nil, err
		}
	} else {
		text := m.Body
		switch {
		case m.Title != "" && m.Body != "":
			text = m.Title + ": " + m.Body
		case m.Body == "":
			text = m.Title
		}
		for _, r := range m.Rendered { // plain text has no buttons: a link to the page that asks first
			text += "\n" + r.Label + ": " + r.Confirm
		}
		b = []byte(text)
	}
	if len(b) > maxMQTTPayload {
		return nil, fmt.Errorf("mqtt: the message is %d bytes, at most %d", len(b), maxMQTTPayload)
	}
	return b, nil
}

const (
	mqttConnectType = 0x10
	mqttConnack     = 2
	mqttPublishQoS1 = 0x32
	mqttPuback      = 4
)

func mqttString(b *bytes.Buffer, s string) {
	_ = binary.Write(b, binary.BigEndian, uint16(len(s)))
	b.WriteString(s)
}

// mqttPacket frames a packet: the first byte, the remaining length (1 to 4 bytes, 7 bits each) and the body.
func mqttPacket(first byte, body []byte) []byte {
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

// mqttRead reads one packet: its type (the high nibble of the first byte) and its body.
func mqttRead(r io.Reader) (typ int, body []byte, err error) {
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
	if n > maxMQTTPayload*2 {
		return 0, nil, errors.New("a packet that is too long")
	}
	body = make([]byte, n)
	if _, err = io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	return int(first[0] >> 4), body, nil
}

func mqttConnect(rw io.ReadWriter, clientID, user, password string) error {
	var b bytes.Buffer
	mqttString(&b, "MQTT")
	b.WriteByte(4) // protocol level 4: MQTT 3.1.1
	flags := byte(0x02)
	if user != "" {
		flags |= 0x80
		if password != "" {
			flags |= 0x40
		}
	}
	b.WriteByte(flags)
	_ = binary.Write(&b, binary.BigEndian, uint16(30)) // keep alive
	mqttString(&b, clientID)
	if user != "" {
		mqttString(&b, user)
		if password != "" {
			mqttString(&b, password)
		}
	}
	if _, err := rw.Write(mqttPacket(mqttConnectType, b.Bytes())); err != nil {
		return err
	}
	typ, body, err := mqttRead(rw)
	if err != nil {
		return fmt.Errorf("waiting for the broker's answer to CONNECT: %w", err)
	}
	if typ != mqttConnack || len(body) != 2 {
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

func mqttPublish(rw io.ReadWriter, topic string, payload []byte, id uint16) error {
	var b bytes.Buffer
	mqttString(&b, topic)
	_ = binary.Write(&b, binary.BigEndian, id)
	b.Write(payload)
	if _, err := rw.Write(mqttPacket(mqttPublishQoS1, b.Bytes())); err != nil {
		return err
	}
	typ, body, err := mqttRead(rw)
	if err != nil {
		return fmt.Errorf("waiting for the broker to acknowledge the message: %w", err)
	}
	if typ != mqttPuback || len(body) != 2 {
		return fmt.Errorf("the broker answered PUBLISH with packet type %d", typ)
	}
	if got := binary.BigEndian.Uint16(body); got != id {
		return fmt.Errorf("the broker acknowledged packet %d, not %d", got, id)
	}
	return nil
}
