// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// matterWSLimit bounds one message from the Matter server: get_nodes carries every node's attributes (about 7 kB a node).
const matterWSLimit = 16 << 20

// MatterNodes counts the nodes of the Matter server listening on 127.0.0.1:port through its WebSocket API (/ws, command get_nodes), for a host
// where Hermes cannot read the server's data through Docker (docs/haos.md). It is a client for this one exchange: it sends one masked text frame
// and reads text frames, joined from fragments, until the answer to its message comes.
func MatterNodes(ctx context.Context, port string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var key [16]byte
	_, _ = rand.Read(key[:])
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+port+"/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(key[:]))
	req.Header.Set("Sec-WebSocket-Version", "13")
	if err := req.Write(conn); err != nil {
		return 0, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return 0, fmt.Errorf("websocket upgrade refused: %s", resp.Status)
	}
	if err := writeWSText(conn, []byte(`{"message_id":"hermes-nodes","command":"get_nodes"}`)); err != nil {
		return 0, err
	}
	for {
		msg, err := readWSText(br)
		if err != nil {
			return 0, err
		}
		var m struct {
			MessageID string            `json:"message_id"`
			Result    []json.RawMessage `json:"result"`
			ErrorCode *int              `json:"error_code"`
		}
		if json.Unmarshal(msg, &m) != nil || m.MessageID != "hermes-nodes" {
			continue // the server's greeting (its info) and events
		}
		if m.ErrorCode != nil {
			return 0, fmt.Errorf("get_nodes: error %d", *m.ErrorCode)
		}
		return len(m.Result), nil
	}
}

// writeWSText sends one text frame, masked as a client must.
func writeWSText(w io.Writer, p []byte) error {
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

// readWSText returns the next whole text message. Control frames (ping, pong) and binary messages are skipped; a close frame ends it.
func readWSText(r io.Reader) ([]byte, error) {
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
		if n > matterWSLimit || uint64(len(msg))+n > matterWSLimit {
			return nil, errors.New("websocket message too large")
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
			return nil, errors.New("websocket closed by the server")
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
