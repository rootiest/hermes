// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package edgedns

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

// FetchTimeout is how long a live target's check may take at one host.
const FetchTimeout = 10 * time.Second

// Serves fetches a live target's check URL at one host's public address (curl --resolve: the name stays, for TLS and Host) and says whether that
// edge serves: an answer under 400. Redirects are not followed, so a 3xx counts.
func Serves(ctx context.Context, check, public string) (bool, string) {
	code, status := fetch(ctx, check, public)
	return code > 0 && code < 400, status
}

// Answers fetches a group's check URL at its home's public address and says whether anything answered at all, a 5xx too: the failover checks'
// http (a home that answers is alive; docs/rollout/failover.md, "The checks"), seen from a witness.
func Answers(ctx context.Context, check, public string) (bool, string) {
	code, status := fetch(ctx, check, public)
	return code > 0, status
}

// fetch is one GET of url at public:443, its status code (0 when nothing answered) and how it reads.
func fetch(ctx context.Context, check, public string) (int, string) {
	u, err := url.Parse(check)
	if err != nil {
		return 0, err.Error()
	}
	dialer := &net.Dialer{Timeout: FetchTimeout}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, net.JoinHostPort(public, "443"))
		},
		TLSClientConfig:   &tls.Config{ServerName: u.Hostname()},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: FetchTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, check, nil)
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("User-Agent", "hermes-edge-check")
	resp, err := c.Do(req)
	if err != nil {
		return 0, "no answer"
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Status
}

// ARecord is the A record of a target name, and its zone's id. found is false when there is none; more than one is an error (a target holds one
// address).
func (c *Client) ARecord(ctx context.Context, name string) (zoneID string, rec Record, found bool, err error) {
	var zs []struct{ ID, Name string }
	if err := c.do(ctx, http.MethodGet, "/zones?per_page=50", nil, &zs); err != nil {
		return "", Record{}, false, err
	}
	var zones []Zone
	for _, z := range zs {
		zones = append(zones, Zone{ID: z.ID, Name: z.Name})
	}
	if z, ok := ZoneOf(zones, name); ok {
		zoneID = z.ID
	}
	if zoneID == "" {
		return "", Record{}, false, fmt.Errorf("no zone the token sees holds %s", name)
	}
	var rs []Record
	q := url.Values{"type": {"A"}, "name": {name}}
	if err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(zoneID)+"/dns_records?"+q.Encode(), nil, &rs); err != nil {
		return zoneID, Record{}, false, err
	}
	switch len(rs) {
	case 0:
		return zoneID, Record{}, false, nil
	case 1:
		return zoneID, rs[0], true, nil
	}
	return zoneID, Record{}, false, fmt.Errorf("%s has %d A records; a target holds one", name, len(rs))
}

// PointA points a target's A record at an address (not proxied, with the targets' TTL): the record when it exists (id), else a new one.
func (c *Client) PointA(ctx context.Context, zoneID, id, name, addr string, ttl int) error {
	body, _ := json.Marshal(map[string]any{"type": "A", "name": name, "content": addr, "ttl": ttl, "proxied": false})
	if id == "" {
		return c.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(zoneID)+"/dns_records", bytes.NewReader(body), nil)
	}
	return c.do(ctx, http.MethodPatch, "/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(id), bytes.NewReader(body), nil)
}
