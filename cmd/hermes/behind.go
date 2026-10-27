// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// behindGrace is how long a host may run an older deploy than a peer before it says so: a deploy goes host by host and retries the ones it
// could not reach (up to 15 minutes apart), so a few minutes behind is a deploy under way, half an hour is one that did not reach this host.
const behindGrace = 30 * time.Minute

// manifestSignedAt is when the manifest at path was signed, from its .sig (zero when it has none).
func manifestSignedAt(path string) time.Time {
	sig, err := os.ReadFile(path + ".sig")
	if err != nil {
		return time.Time{}
	}
	at, err := trust.SignedAt(sig)
	if err != nil {
		return time.Time{}
	}
	return at
}

// fileSHA256 is the hex SHA-256 of a file, "" when it cannot be read.
func fileSHA256(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ahead is the peer whose deploy is newest, when it is newer than this host's: a manifest signed later (every deploy signs afresh). Peers that did
// not answer are left out: their view is old.
func ahead(self string, signed time.Time, fleet []api.HostEntry) (peer, version string, at time.Time) {
	var es []api.HostEntry
	for _, e := range fleet {
		if e.Name == self || e.Stale || e.View == nil || e.View.Snapshot == nil || e.View.Snapshot.Host.ManifestSigned == nil {
			continue
		}
		es = append(es, e)
	}
	sort.Slice(es, func(i, j int) bool { return es[i].Name < es[j].Name })
	for _, e := range es {
		h := e.View.Snapshot.Host
		if h.ManifestSigned.After(signed) && h.ManifestSigned.After(at) {
			peer, version, at = e.Name, h.Hermes, *h.ManifestSigned
		}
	}
	return peer, version, at
}

// behindWatch looks at the fleet every interval and says, as a problem of this host, when it has run an older deploy than a peer for longer
// than behindGrace: the deploy did not reach it, and a person has to deploy it again (deploy.sh retries only while it runs).
type behindWatch struct {
	self    string
	version string
	signed  time.Time
	collect func(context.Context) []api.HostEntry
	now     func() time.Time

	mu    sync.Mutex
	since time.Time // when a newer peer was first seen; zero when none
	line  string
}

func (b *behindWatch) check(ctx context.Context) {
	now := b.now()
	peer, version, at := ahead(b.self, b.signed, b.collect(ctx))
	b.mu.Lock()
	defer b.mu.Unlock()
	if peer == "" {
		b.since, b.line = time.Time{}, ""
		return
	}
	if b.since.IsZero() {
		b.since = now
	}
	b.line = ""
	if now.Sub(b.since) >= behindGrace {
		mine := "an unsigned manifest"
		if !b.signed.IsZero() {
			mine = "the manifest signed " + b.signed.UTC().Format("2006-01-02 15:04") + " UTC"
		}
		b.line = fmt.Sprintf("hermes behind the fleet since %s UTC: it runs %s with %s, %s runs %s with the manifest signed %s UTC; deploy it again (make deploy HOSTS=%s)",
			b.since.UTC().Format("2006-01-02 15:04"), b.version, mine, peer, version, at.UTC().Format("2006-01-02 15:04"), b.self)
	}
}

// Problems is the line, when there is one.
func (b *behindWatch) Problems(context.Context) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.line == "" {
		return nil
	}
	return []string{b.line}
}

func (b *behindWatch) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		b.check(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
