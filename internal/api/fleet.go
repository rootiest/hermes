// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// DefaultPort is the API's TCP port (a placeholder fixed in review, see docs/design.md section 13).
const DefaultPort = 8421

// HostEntry is one host in the fleet view. A host that did not answer carries its last-known view, marked stale.
type HostEntry struct {
	Name       string        `json:"name"`
	Self       bool          `json:"self,omitempty"`
	Stale      bool          `json:"stale,omitempty"`
	AgeSeconds int64         `json:"age_seconds"` // seconds since the view's scan; -1 when there is no view (the peer never answered, or this host has not scanned yet)
	Error      string        `json:"error,omitempty"`
	View       *catalog.View `json:"view,omitempty"`
}

// Fleet asks every other host for its snapshot and combines them with this host's.
type Fleet struct {
	Self     string
	Manifest *manifest.Manifest
	Local    func() *catalog.View
	Client   *http.Client
	Timeout  time.Duration              // per peer (default 3s)
	PeerURL  func(manifest.Host) string // default: http://<tailnet>:DefaultPort
	Now      func() time.Time

	mu   sync.Mutex
	last map[string]cached
}

type cached struct {
	view *catalog.View
	at   time.Time
}

// Collect gathers the fleet view. Peers are queried concurrently; the result is sorted by host name.
func (f *Fleet) Collect(ctx context.Context) []HostEntry {
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	if f.Timeout <= 0 {
		f.Timeout = 3 * time.Second
	}
	if f.Client == nil {
		f.Client = &http.Client{}
	}
	if f.PeerURL == nil {
		f.PeerURL = func(h manifest.Host) string {
			return "http://" + net.JoinHostPort(h.Tailnet, strconv.Itoa(DefaultPort))
		}
	}

	names := make([]string, 0, len(f.Manifest.Hosts))
	for n, h := range f.Manifest.Hosts {
		if n == f.Self || h.ServesAPI() { // a host with no API has no view to give
			names = append(names, n)
		}
	}
	sort.Strings(names)

	out := make([]HostEntry, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		out[i] = HostEntry{Name: n, AgeSeconds: -1}
		if n == f.Self {
			out[i].Self = true
			if v := f.Local(); v != nil {
				out[i].View = v
				out[i].AgeSeconds = int64(now().Sub(v.Snapshot.TakenAt).Seconds())
			} else {
				out[i].Error = "no scan yet"
			}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := f.fetch(ctx, f.Manifest.Hosts[n])
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.last == nil {
				f.last = map[string]cached{}
			}
			if err == nil {
				f.last[n] = cached{view: v, at: now()}
				out[i].View = v
				out[i].AgeSeconds = int64(now().Sub(v.Snapshot.TakenAt).Seconds())
				return
			}
			out[i].Error = err.Error()
			out[i].Stale = true
			if c, ok := f.last[n]; ok {
				out[i].View = c.view
				out[i].AgeSeconds = int64(now().Sub(c.view.Snapshot.TakenAt).Seconds())
			}
		}()
	}
	wg.Wait()
	return out
}

func (f *Fleet) fetch(ctx context.Context, h manifest.Host) (*catalog.View, error) {
	ctx, cancel := context.WithTimeout(ctx, f.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.PeerURL(h)+"/v1/snapshot", nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("peer answered %s", resp.Status)
	}
	var v catalog.View
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return nil, fmt.Errorf("peer sent an unreadable snapshot: %w", err)
	}
	if v.Snapshot == nil {
		return nil, fmt.Errorf("peer sent no snapshot")
	}
	return &v, nil
}
