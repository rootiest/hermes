// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package netprobe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/mqttc"
)

// Presence values of <prefix>/status, all retained.
const (
	StatusOnline  = "online"  // connected
	StatusOffline = "offline" // the broker lost the connection (the will): the host, its network or Hermes went away without saying so
	StatusStopped = "stopped" // Hermes stopped cleanly (a restart, a deploy): the host was up when it did
)

// Publisher keeps one connection to the first broker that takes it, with a will that marks the host offline, and publishes each measurement retained to
// <prefix>/net. It reconnects on its own; while connected to a broker that is not the first, it tries the first again every Prefer.
type Publisher struct {
	Endpoints []string // mqtt://host:port, in order of preference
	User      string
	Password  string
	ClientID  string // not the notifier's: two connections with one id push each other off, and every push would fire the will
	Prefix    string
	KeepAlive time.Duration // default 60s
	Prefer    time.Duration // default 10m
	Dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	Logf      func(format string, a ...any)
	Redact    func(string) string // takes the password out of an error

	mu     sync.Mutex
	latest []byte
	wake   chan struct{}
	once   sync.Once
}

func (p *Publisher) init() { p.once.Do(func() { p.wake = make(chan struct{}, 1) }) }

// Update hands over the newest measurement (JSON). Only the newest is kept: one the connection could not take yet is replaced, not queued.
func (p *Publisher) Update(payload []byte) {
	p.init()
	p.mu.Lock()
	p.latest = payload
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Publisher) take() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.latest
}

func (p *Publisher) logf(format string, a ...any) {
	if p.Logf == nil {
		return
	}
	msg := fmt.Sprintf(format, a...)
	if p.Redact != nil {
		msg = p.Redact(msg)
	}
	p.Logf("%s", msg)
}

func (p *Publisher) keepAlive() time.Duration {
	if p.KeepAlive > 0 {
		return p.KeepAlive
	}
	return 60 * time.Second
}

func (p *Publisher) prefer() time.Duration {
	if p.Prefer > 0 {
		return p.Prefer
	}
	return 10 * time.Minute
}

// Run publishes until ctx ends, then marks the host stopped and disconnects.
func (p *Publisher) Run(ctx context.Context) {
	p.init()
	backoff := 5 * time.Second
	var lastErr string
	for ctx.Err() == nil {
		s, idx, err := p.connect(ctx)
		if err != nil {
			if err.Error() != lastErr { // one line per kind of failure, not one a minute
				p.logf("netprobe: no MQTT broker took the connection: %v", err)
				lastErr = err.Error()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 2*time.Minute)
			continue
		}
		backoff, lastErr = 5*time.Second, ""
		p.logf("netprobe: publishing to %s as %s/{status,net}", p.Endpoints[idx], p.Prefix)
		if err := p.serve(ctx, s, idx); err != nil {
			p.logf("netprobe: lost the broker %s: %v", p.Endpoints[idx], err)
		}
		s.close()
	}
}

type session struct {
	conn net.Conn
	id   uint16
	ka   time.Duration
}

func (s *session) close() { s.conn.Close() }

func (s *session) publish(topic string, payload []byte) error {
	s.id++
	if s.id == 0 {
		s.id = 1
	}
	_ = s.conn.SetDeadline(time.Now().Add(15 * time.Second))
	return mqttc.Publish(s.conn, topic, payload, s.id, true)
}

func (s *session) ping() error {
	_ = s.conn.SetDeadline(time.Now().Add(15 * time.Second))
	return mqttc.Ping(s.conn)
}

// connect takes the endpoints in order and returns the first session a broker accepts, with "online" published.
func (p *Publisher) connect(ctx context.Context) (*session, int, error) {
	var errs []error
	for i, ep := range p.Endpoints {
		s, err := p.dial(ctx, ep)
		if err == nil {
			return s, i, nil
		}
		errs = append(errs, err)
	}
	return nil, 0, errors.Join(errs...)
}

func (p *Publisher) dial(ctx context.Context, ep string) (*session, error) {
	u, err := url.Parse(ep)
	if err != nil || u.Scheme != "mqtt" || u.Host == "" {
		return nil, fmt.Errorf("%s: the endpoint must be mqtt://host:port", ep)
	}
	dial := p.Dial
	if dial == nil {
		d := net.Dialer{Timeout: 10 * time.Second}
		dial = d.DialContext
	}
	conn, err := dial(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("mqtt %s: %w", u.Host, err)
	}
	s := &session{conn: conn, ka: p.keepAlive()}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	err = mqttc.Connect(conn, mqttc.ConnectOptions{
		ClientID: p.ClientID, User: p.User, Password: p.Password, KeepAlive: uint16(s.ka / time.Second),
		Will: &mqttc.Will{Topic: p.Prefix + "/status", Payload: []byte(StatusOffline), Retain: true},
	})
	if err == nil {
		err = s.publish(p.Prefix+"/status", []byte(StatusOnline))
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("mqtt %s: %w", u.Host, err)
	}
	return s, nil
}

// serve publishes on the session until it fails, ctx ends (stopped, nil) or it is time to go back to the first broker (nil).
func (p *Publisher) serve(ctx context.Context, s *session, idx int) error {
	if b := p.take(); b != nil {
		if err := s.publish(p.Prefix+"/net", b); err != nil {
			return err
		}
	}
	tick := time.NewTicker(s.ka / 2)
	defer tick.Stop()
	var back <-chan time.Time
	backTimer := time.NewTimer(p.prefer())
	defer backTimer.Stop()
	if idx > 0 {
		back = backTimer.C
	}
	for {
		select {
		case <-ctx.Done():
			_ = s.publish(p.Prefix+"/status", []byte(StatusStopped))
			_ = mqttc.Disconnect(s.conn)
			return nil
		case <-p.wake:
			if err := s.publish(p.Prefix+"/net", p.take()); err != nil {
				return err
			}
		case <-tick.C:
			if err := s.ping(); err != nil {
				return err
			}
		case <-back:
			// the first broker may be back: try it before leaving this one, and leave nothing retained here that would go stale
			first, err := p.dial(ctx, p.Endpoints[0])
			if err != nil {
				backTimer.Reset(p.prefer())
				continue
			}
			_ = s.publish(p.Prefix+"/net", nil) // an empty retained message deletes the retained one
			_ = s.publish(p.Prefix+"/status", nil)
			_ = mqttc.Disconnect(s.conn)
			s.close()
			p.logf("netprobe: back on %s", p.Endpoints[0])
			*s = *first
			idx, back = 0, nil
			if b := p.take(); b != nil {
				if err := s.publish(p.Prefix+"/net", b); err != nil {
					return err
				}
			}
		}
	}
}
