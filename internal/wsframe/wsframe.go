// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package wsframe is the little of the WebSocket protocol (RFC 6455) Hermes's clients need: the upgrade handshake, sending a masked text frame,
// and reading whole text messages joined from fragments. It is a client side only, for short exchanges with a local server (the Matter server's
// get_nodes, Home Assistant's Repairs commands); it does not answer pings, which these exchanges are too short to need.
package wsframe

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
)

// Conn is an open WebSocket connection: write to Conn, read frames from R (it may already hold bytes that came with the handshake).
type Conn struct {
	net.Conn
	R *bufio.Reader
}

// Dial connects to u (scheme http or https, ws or wss) and upgrades the connection. The connection's deadline is ctx's deadline, when it has one.
func Dial(ctx context.Context, u *url.URL) (*Conn, error) {
	secure := false
	switch u.Scheme {
	case "http", "ws":
	case "https", "wss":
		secure = true
	default:
		return nil, fmt.Errorf("websocket: unsupported scheme %q", u.Scheme)
	}
	addr := u.Host
	if u.Port() == "" {
		port := "80"
		if secure {
			port = "443"
		}
		addr = net.JoinHostPort(u.Hostname(), port)
	}
	var conn net.Conn
	var err error
	if secure {
		d := tls.Dialer{Config: &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}}
		conn, err = d.DialContext(ctx, "tcp", addr)
	} else {
		var d net.Dialer
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var key [16]byte
	_, _ = rand.Read(key[:])
	hu := *u
	hu.Scheme = "http"
	if secure {
		hu.Scheme = "https"
	}
	req, err := http.NewRequest(http.MethodGet, hu.String(), nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(key[:]))
	req.Header.Set("Sec-WebSocket-Version", "13")
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("websocket upgrade refused: %s", resp.Status)
	}
	return &Conn{Conn: conn, R: br}, nil
}

// WriteText sends one text frame, masked as a client must.
func WriteText(w io.Writer, p []byte) error {
	hdr := []byte{0x81}
	switch n := len(p); {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n < 1<<16:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = binary.BigEndian.AppendUint64(append(hdr, 0x80|127), uint64(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	hdr = append(hdr, mask[:]...)
	out := make([]byte, len(p))
	for i, c := range p {
		out[i] = c ^ mask[i%4]
	}
	_, err := w.Write(append(hdr, out...))
	return err
}

// ErrTooLarge is returned for a message over the reader's limit.
var ErrTooLarge = errors.New("websocket message too large")

// ErrClosed is returned when the server sends a close frame.
var ErrClosed = errors.New("websocket closed by the server")

// ReadText returns the next whole text message, at most limit bytes. Control frames (ping, pong) and binary messages are skipped; a close frame ends it.
func ReadText(r io.Reader, limit uint64) ([]byte, error) {
	var msg []byte
	text := false
	for {
		var h [2]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return nil, err
		}
		fin, op, masked := h[0]&0x80 != 0, h[0]&0x0f, h[1]&0x80 != 0
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > limit || uint64(len(msg))+n > limit {
			return nil, ErrTooLarge
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(r, mask[:]); err != nil {
				return nil, err
			}
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(r, p); err != nil {
			return nil, err
		}
		if masked {
			for i := range p {
				p[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8:
			return nil, ErrClosed
		case 0x9, 0xa:
			continue
		case 0x1, 0x2:
			text, msg = op == 0x1, p
		case 0x0:
			msg = append(msg, p...)
		}
		if fin && op != 0x9 && op != 0xa {
			if text {
				return msg, nil
			}
			msg = nil
		}
	}
}
