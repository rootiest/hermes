// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"net"
	"time"
)

// DialFunc opens a connection (net.Dialer.DialContext has this shape); tests replace it.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Online reports whether this host can reach the internet: it resolves and connects to google.com or cloudflare.com on port 443, so a
// broken DNS counts as offline too. The bash heartbeat sent an ICMP ping, which an unprivileged service cannot do (docs/rollout/heartbeat.md).
func Online(ctx context.Context, dial DialFunc) bool {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	for _, host := range []string{"google.com", "cloudflare.com"} {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		conn, err := dial(c, "tcp", net.JoinHostPort(host, "443"))
		cancel()
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}
