// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/wsframe"
)

// fakeMatter is a Matter server's /ws: it greets, sends an event, pings, then answers get_nodes in two fragments.
func fakeMatter(t *testing.T, nodes int, errorCode bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" || r.Header.Get("Upgrade") != "websocket" || r.Header.Get("Sec-WebSocket-Key") == "" {
			http.Error(w, "not a websocket", http.StatusBadRequest)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		frame := func(op byte, fin bool, p []byte) {
			b0 := op
			if fin {
				b0 |= 0x80
			}
			hdr := []byte{b0}
			if len(p) < 126 {
				hdr = append(hdr, byte(len(p)))
			} else {
				hdr = append(hdr, 126, byte(len(p)>>8), byte(len(p)))
			}
			_, _ = rw.Write(append(hdr, p...))
		}
		frame(0x1, true, []byte(`{"fabric_id":2,"schema_version":14}`))
		_ = rw.Flush()
		msg, err := wsframe.ReadText(bufio.NewReader(rw), 1<<20)
		if err != nil {
			t.Error(err)
			return
		}
		var m struct {
			MessageID string `json:"message_id"`
			Command   string `json:"command"`
		}
		if json.Unmarshal(msg, &m) != nil || m.Command != "get_nodes" {
			t.Errorf("client sent %s", msg)
			return
		}
		frame(0x1, true, []byte(`{"event":"node_updated","data":{}}`))
		frame(0x9, true, nil)
		var result string
		if errorCode {
			result = `{"message_id":"` + m.MessageID + `","error_code":5}`
		} else {
			items := make([]string, nodes)
			for i := range items {
				items[i] = `{"node_id":` + strings.Repeat("1", i+1) + `,"attributes":{"x":"` + strings.Repeat("a", 200) + `"}}`
			}
			result = `{"message_id":"` + m.MessageID + `","result":[` + strings.Join(items, ",") + `]}`
		}
		half := len(result) / 2
		frame(0x1, false, []byte(result[:half]))
		frame(0x0, true, []byte(result[half:]))
		_ = rw.Flush()
	}))
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	return port
}

func TestMatterNodesCountsThroughTheAPI(t *testing.T) {
	n, err := MatterNodes(context.Background(), fakeMatter(t, 3, false))
	if err != nil || n != 3 {
		t.Fatalf("got %d, %v; want 3 nodes", n, err)
	}
}

func TestMatterNodesReportsAnError(t *testing.T) {
	if _, err := MatterNodes(context.Background(), fakeMatter(t, 0, true)); err == nil || !strings.Contains(err.Error(), "error 5") {
		t.Fatalf("err = %v, want the server's error", err)
	}
}

func TestMatterNodesWithNothingListening(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	l.Close()
	if _, err := MatterNodes(context.Background(), port); err == nil {
		t.Fatal("no server, no error")
	}
}
