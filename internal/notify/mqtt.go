// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/mqttc"
)

// MQTTAdapter publishes to an MQTT 3.1.1 broker at QoS 1 and waits for the broker's acknowledgement (through internal/mqttc, so Hermes does not take a
// dependency for a message of a few hundred bytes). Brokers here run on the tailnet without TLS, as the bash alerts' mosquitto_pub does.
type MQTTAdapter struct {
	Topic   string
	User    string
	Payload string // manifest.PayloadText (default) or manifest.PayloadJSON
	Self    string // the host, in the client id
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)
}

const maxMQTTPayload = mqttc.MaxPayload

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
	// a context that ends unblocks the reads below with a timeout. Closing the connection would do it too, but read as if the broker had hung up
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	clientID := "hermes-" + a.Self
	if a.Self == "" {
		clientID = "hermes"
	}
	if err := mqttc.Connect(conn, mqttc.ConnectOptions{ClientID: clientID, User: a.User, Password: secret, KeepAlive: 30}); err != nil {
		return fmt.Errorf("mqtt %s: %w", u.Host, err)
	}
	if err := mqttc.Publish(conn, a.Topic, payload, 1, false); err != nil {
		return fmt.Errorf("mqtt %s: %w", u.Host, err)
	}
	_ = mqttc.Disconnect(conn) // the message is already acknowledged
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
