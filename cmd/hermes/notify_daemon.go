// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// hostNotifies says whether this host has anything to notify with: notifiers in the manifest, or the witness's M2 ntfy_env. A host with neither gets no
// engine and no outbox, and POST /v1/notify answers 403 there.
func hostNotifies(m *manifest.Manifest, self string) bool {
	h := m.Hosts[self]
	return len(m.Notifiers) > 0 || (h.Notify != nil && h.Notify.NtfyEnv != "")
}

// startNotify starts this host's notification engine: it takes what POST /v1/notify is given, drains the outbox of messages no notifier took, and says in
// /problems when messages have waited too long or were lost. It returns the engine (nil when the host has nothing to notify with, or its secrets cannot be
// read: that is logged and reported on /problems, and the daemon carries on), the lines for /problems and what stops it.
func startNotify(ctx context.Context, m *manifest.Manifest, self, home string) (*notify.Engine, func(context.Context) []string, func()) {
	none := func() {}
	if !hostNotifies(m, self) {
		return nil, nil, none
	}
	off := func(err error) func(context.Context) []string {
		line := "notifications daemon off: " + cleanProblemText(err.Error())
		return func(context.Context) []string { return []string{line} }
	}
	secrets, err := loadHostSecrets("", m.Hosts[self], home)
	if err != nil {
		log.Printf("hermes: notifications are off on %s: %v", self, err)
		return nil, off(err), none
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("hermes: notifications are off on %s: %v", self, err)
		return nil, off(err), none
	}
	e, err := notify.New(notify.Config{Manifest: m, Self: self, Home: home, Secrets: secrets, Store: db})
	if err != nil {
		log.Printf("hermes: notifications are off on %s: %v", self, err)
		db.Close()
		return nil, off(err), none
	}
	useHostKey(e, m, self)
	useMaintenance(e)
	e.ActionsEnabled = true // the routes a press goes to are served (startActor, docs/rollout/failover.md E4d); only the manifest's actions.ops may be carried
	nctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); e.RunOutbox(nctx, 5*time.Second, log.Printf) }()
	if n := len(m.Notifiers); n > 0 {
		log.Printf("hermes: notifications: %d notifier(s), relay %v, queued messages are retried until they expire after %s", n, e.Relay, e.ExpireAfter)
	} else {
		log.Printf("hermes: notifications: the ntfy_env of %s as the one notifier", self)
	}
	return e, e.Problems, func() { cancel(); wg.Wait(); db.Close() }
}

// joinProblems makes one source of /problems lines of several (a nil one is skipped).
func joinProblems(sources ...func(context.Context) []string) func(context.Context) []string {
	return func(ctx context.Context) []string {
		var out []string
		for _, f := range sources {
			if f != nil {
				out = append(out, f(ctx)...)
			}
		}
		return out
	}
}

// reloadNotify reads this host's notify secrets and host key again and gives them to the running engine: what a restart would load, without dropping the
// API, the outbox or anything else. A secrets file that cannot be read leaves the engine as it was. It returns what it loaded, for the log.
func reloadNotify(e *notify.Engine, m *manifest.Manifest, self, home string) (string, error) {
	secrets, err := loadHostSecrets("", m.Hosts[self], home)
	if err != nil {
		return "", err
	}
	k := loadHostKey(m, self, defaultHostKey())
	var sign func(req *http.Request, body []byte, target string) error
	key := "no host key"
	if k != nil {
		sign = hostSigner(k, self)
		pub, _ := hostkey.ParsePublic(k.Public())
		key = "host key " + hostkey.Fingerprint(pub)
	}
	if err := e.Reload(secrets, k, sign); err != nil {
		return "", err
	}
	n := 0
	if secrets != nil {
		n = len(secrets.Notifiers)
	}
	return fmt.Sprintf("%d notifier secret(s), %s", n, key), nil
}

// watchReload calls reload for each signal on hup (SIGHUP, which `systemctl --user reload hermes` sends) until ctx ends, and logs what came of it.
func watchReload(ctx context.Context, hup <-chan os.Signal, reload func() (string, error)) {
	watchReloadWithHealth(ctx, hup, reload, nil)
}

func watchReloadWithHealth(ctx context.Context, hup <-chan os.Signal, reload func() (string, error), health *daemonHealth) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			if reload == nil {
				log.Printf("hermes: reload: this host has no notification engine to reload (a restart starts one once its secrets are readable)")
				continue
			}
			if what, err := reload(); err != nil {
				log.Printf("hermes: reload: kept the credentials it had: %v", err)
				health.Set("notify-reload", "notifications reload", "failed", err, 0)
			} else {
				log.Printf("hermes: reload: %s", what)
				health.Set("notify-reload", "", "", nil, 0)
			}
		}
	}
}
