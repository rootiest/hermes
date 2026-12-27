// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/probe"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// readOnlyEvery is how often the daemon looks whether its file systems still take writes.
const readOnlyEvery = time.Minute

// readOnlyWatch says when a file system of this host has turned read-only, as a kernel makes one whose data it no longer trusts: a line on /problems for as
// long as it lasts, and one critical message. It keeps what it knows in memory, and the message goes through no state database, which can be on that disk.
type readOnlyWatch struct {
	host     string // as a person calls it
	paths    []string
	readOnly func(path string) bool
	send     func(ctx context.Context, title, body string) error // nil: this host has nothing to notify with
	now      func() time.Time

	mu    sync.Mutex
	path  string // the first of paths that is read-only; "" when none is
	since time.Time
	told  bool // the message was taken; until then it is tried at every check
}

func (w *readOnlyWatch) check(ctx context.Context) {
	path := ""
	for _, p := range w.paths {
		if w.readOnly(p) {
			path = p
			break
		}
	}
	w.mu.Lock()
	switch {
	case path == "":
		if w.path != "" {
			log.Printf("hermes: %s takes writes again", w.path)
		}
		w.path, w.told = "", false
	case w.path == "":
		w.path, w.since = path, w.now()
		log.Printf("hermes: %s is read-only", path)
	}
	path, since, tell := w.path, w.since.UTC().Format("2006-01-02 15:04 UTC"), w.path != "" && !w.told && w.send != nil
	w.mu.Unlock()
	if !tell {
		return
	}
	err := w.send(ctx, w.host+"'s disk is read-only", fmt.Sprintf("The file system of %s on %s takes no more writes (seen %s). What runs there can no longer save anything, and neither can the "+
		"system's log or Hermes's history. The kernel says why, in memory only: read it with `sudo dmesg` before the host is restarted.", path, w.host, since))
	if err != nil {
		log.Printf("hermes: telling that %s is read-only (tried again in %s): %v", path, readOnlyEvery, err)
		return
	}
	w.mu.Lock()
	w.told = true
	w.mu.Unlock()
}

// Problems is the line, while a file system is read-only.
func (w *readOnlyWatch) Problems(context.Context) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.path == "" {
		return nil
	}
	return []string{fmt.Sprintf("filesystem %s read-only since %s: nothing on it can be saved", w.path, w.since.UTC().Format("2006-01-02 15:04 UTC"))}
}

func (w *readOnlyWatch) run(ctx context.Context) {
	t := time.NewTicker(readOnlyEvery)
	defer t.Stop()
	for {
		w.check(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// startReadOnlyWatch watches the root file system and the one Hermes keeps its state on until ctx ends, and returns the lines for /problems.
func startReadOnlyWatch(ctx context.Context, m *manifest.Manifest, self, home string) func(context.Context) []string {
	data := dataDir()
	readOnly := func(path string) bool {
		if path == data { // the only one of the two Hermes can try a write on
			return probe.RefusesWrites(path)
		}
		return probe.ReadOnly(path)
	}
	w := &readOnlyWatch{host: nicknameOf(m, self), paths: []string{"/", data}, readOnly: readOnly, send: disklessSender(m, self, home, manifest.SeverityCritical), now: time.Now}
	go w.run(ctx)
	return w.Problems
}

// disklessSender sends messages of one severity with an engine of its own that has no state database: nothing is logged, deduplicated or queued here, so the
// caller tries again what is not taken. Its secrets are read now, while the disk is well, and again for each message when they can be. nil when this host
// has nothing to notify with.
func disklessSender(m *manifest.Manifest, self, home string, severity string) func(ctx context.Context, title, body string) error {
	if !hostNotifies(m, self) {
		return nil
	}
	engine := func() (*notify.Engine, error) {
		secrets, err := loadHostSecrets("", m.Hosts[self], home)
		if err != nil {
			return nil, err
		}
		e, err := notify.New(notify.Config{Manifest: m, Self: self, Home: home, Secrets: secrets})
		if err != nil {
			return nil, err
		}
		useHostKey(e, m, self)
		return e, nil
	}
	kept, _ := engine() // startNotify says what is wrong with the secrets
	return func(ctx context.Context, title, body string) error {
		e, err := engine()
		if err != nil {
			if e = kept; e == nil {
				return err
			}
		}
		rc, err := e.Send(ctx, notify.Message{Source: self + "/disk", Severity: severity, Title: title, Body: body})
		switch {
		case err != nil:
			return err
		case rc.Status != state.NotifyDelivered:
			return errors.New(rc.Error)
		}
		return nil
	}
}
