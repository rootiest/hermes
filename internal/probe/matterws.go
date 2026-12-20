// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/wsframe"
)

// matterWSLimit bounds one message from the Matter server: get_nodes carries every node's attributes (about 7 kB a node).
const matterWSLimit = 16 << 20

// MatterNodes counts the nodes of the Matter server listening on 127.0.0.1:port through its WebSocket API (/ws, command get_nodes), for a host
// where Hermes cannot read the server's data through Docker (docs/haos.md). It is a client for this one exchange: it sends one masked text frame
// and reads text frames, joined from fragments, until the answer to its message comes.
func MatterNodes(ctx context.Context, port string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := wsframe.Dial(ctx, &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", port), Path: "/ws"})
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if err := wsframe.WriteText(conn, []byte(`{"message_id":"hermes-nodes","command":"get_nodes"}`)); err != nil {
		return 0, err
	}
	for {
		msg, err := wsframe.ReadText(conn.R, matterWSLimit)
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
