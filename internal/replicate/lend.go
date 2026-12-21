// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// Lender serves a backup's standby copies to the home during a failback (docs/rollout/failover.md, M4d, E3): the M3 owner's snapshots, tree manifests and files,
// the other way round, for a window. Only the window's host may fetch, only the services lent, and only until the window closes or ends; outside
// it every service is refused, as one the owner does not serve.
type Lender struct {
	Out  string // where the lent snapshots are kept while the window is open
	Now  func() time.Time
	Logf func(format string, args ...any)

	mu    sync.Mutex
	owner *Owner
	to    string
	until time.Time
	dir   string
}

// ErrLending is returned by Lend when another window is open.
var ErrLending = errors.New("a lending window is already open")

func (l *Lender) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Lend lends services to host until ttl has passed: it snapshots every database now (the services are stopped, so this is the copy the home gets)
// and serves the trees as they are. Opening again for the same host and services replaces the window (a resumed plan); for another, it is refused
// while one is open. A database that could not be snapshotted is an error: a failback must not lend half a service.
func (l *Lender) Lend(ctx context.Context, host string, services []OwnerService, ttl time.Duration) error {
	l.mu.Lock()
	if l.owner != nil && l.to != host && l.now().Before(l.until) {
		l.mu.Unlock()
		return fmt.Errorf("%w (for %s until %s)", ErrLending, l.to, l.until.UTC().Format(time.RFC3339))
	}
	l.mu.Unlock()
	l.Close()
	dir, err := os.MkdirTemp(l.Out, "lend-")
	if err != nil {
		if err := os.MkdirAll(l.Out, 0o700); err != nil {
			return err
		}
		if dir, err = os.MkdirTemp(l.Out, "lend-"); err != nil {
			return err
		}
	}
	svcs := make([]OwnerService, len(services))
	for i, s := range services {
		s.To, s.Stamp, s.Every = []string{host}, "", time.Hour // one snapshot, taken now
		svcs[i] = s
	}
	o := &Owner{Services: svcs, Out: dir, Now: l.Now, Logf: l.Logf, Keep: 1}
	if err := o.Start(); err != nil {
		os.RemoveAll(dir)
		return err
	}
	o.Tick(ctx)
	for _, s := range svcs {
		idx := o.Current(s.Name)
		switch {
		case idx == nil && len(s.Subjects) > 0:
			os.RemoveAll(dir)
			return fmt.Errorf("lending %s: no snapshot was taken", s.Name)
		case idx != nil && len(idx.Errors) > 0:
			os.RemoveAll(dir)
			return fmt.Errorf("lending %s: %v", s.Name, idx.Errors)
		}
		for _, t := range s.Trees {
			if _, err := o.Tree(ctx, s.Name, t.Name); err != nil {
				os.RemoveAll(dir)
				return fmt.Errorf("lending %s: %w", s.Name, err)
			}
		}
	}
	l.mu.Lock()
	l.owner, l.to, l.until, l.dir = o, host, l.now().Add(ttl), dir
	l.mu.Unlock()
	if l.Logf != nil {
		l.Logf("hermes: lending %d service(s) to %s for %s", len(svcs), host, ttl)
	}
	return nil
}

// Close ends the window and removes the lent snapshots; it is not an error when none is open.
func (l *Lender) Close() {
	l.mu.Lock()
	dir, open := l.dir, l.owner != nil
	l.owner, l.to, l.until, l.dir = nil, "", time.Time{}, ""
	l.mu.Unlock()
	if dir != "" {
		os.RemoveAll(dir)
	}
	if open && l.Logf != nil {
		l.Logf("hermes: lending window closed")
	}
}

// current is the open window's owner, or nil when none is open or it has ended.
func (l *Lender) current() *Owner {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owner == nil || !l.now().Before(l.until) {
		return nil
	}
	return l.owner
}

// Allowed says whether host may fetch service now.
func (l *Lender) Allowed(service, host string) bool {
	o := l.current()
	return o != nil && o.Allowed(service, host)
}

// Current is the lent snapshot of service, or nil.
func (l *Lender) Current(service string) *Index {
	if o := l.current(); o != nil {
		return o.Current(service)
	}
	return nil
}

// Open opens a lent snapshot.
func (l *Lender) Open(service, gen, name string) (*os.File, Snapshot, error) {
	if o := l.current(); o != nil {
		return o.Open(service, gen, name)
	}
	return nil, Snapshot{}, ErrNoSuchSnapshot
}

// Tree describes a lent tree.
func (l *Lender) Tree(ctx context.Context, service, name string) (*TreeManifest, error) {
	if o := l.current(); o != nil {
		return o.Tree(ctx, service, name)
	}
	return nil, ErrNoSuchTree
}

// OpenTreeFile opens a file of a lent tree.
func (l *Lender) OpenTreeFile(service, name, rel string) (*os.File, Entry, error) {
	if o := l.current(); o != nil {
		return o.OpenTreeFile(service, name, rel)
	}
	return nil, Entry{}, ErrNoSuchTree
}

// Status says what is lent, to whom and until when.
func (l *Lender) Status() []map[string]any {
	l.mu.Lock()
	o, to, until := l.owner, l.to, l.until
	l.mu.Unlock()
	if o == nil || !l.now().Before(until) {
		return []map[string]any{}
	}
	var out []map[string]any
	for _, s := range o.Services {
		out = append(out, map[string]any{"service": s.Name, "to": to, "until": until.UTC()})
	}
	return out
}

// Dir is the open window's folder (for tests and the log), "" when none is open.
func (l *Lender) Dir() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dir
}
