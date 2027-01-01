// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/probe"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// haosOptions is what runHAOS needs beyond the manifest: where the manifest came from and how it was trusted, as runDaemon found them.
type haosOptions struct {
	listen   string // address for the heartbeat pages (default: every address, at the host's heartbeat_port)
	interval time.Duration
	signed   time.Time
	sha256   string
	ready    chan<- string
}

// runHAOS is the daemon on a Home Assistant OS host (docs/haos.md): Hermes runs there as an add-on, with no Docker socket, no systemd and no way to ask
// tailscaled who is calling. It serves the heartbeat pages (vitals, checks, /problems and /net.json), sends notifications and runs the connectivity
// probe. It serves no API, and runs none of the watchers and tasks that need Docker. The pages listen on every address, for the tailnet address
// refuses every client when bound alone there, and answer tailnet and loopback callers only.
func runHAOS(ctx context.Context, m *manifest.Manifest, self, home string, o haosOptions) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	port := m.Hosts[self].HeartbeatPort
	addr := o.listen
	if addr == "" {
		if port == 0 {
			return fmt.Errorf("%s runs Hermes on %s, where it only serves the heartbeat pages, and has no heartbeat_port", self, manifest.PlatformHAOS)
		}
		addr = net.JoinHostPort("", strconv.Itoa(port))
	}

	w := &catalog.Watcher{
		Manifest: m, Self: self, Interval: o.interval,
		Scan: func(context.Context) (*catalog.Snapshot, error) {
			return haosSnapshot(self, o.signed, o.sha256, time.Now()), nil
		},
	}
	go w.Run(ctx)
	health := newDaemonHealth()
	readOnlyProblems := startReadOnlyWatch(ctx, m, self, home)
	diskProblems := startDiskErrorsWatch(ctx, m, self, home)
	notifier, notifyProblems, closeNotify := startNotify(ctx, m, self, home)
	defer closeNotify()
	if notifier != nil {
		notifier.ActionsEnabled = false // a press is answered through the API, which this host does not serve
	}
	closeAlive := startAliveWatch(ctx, m, self, notifier)
	defer closeAlive()
	go (&state.Watchdog{Path: defaultStatePath(), Every: stateWatchEvery, Logf: log.Printf, OnLost: func(files []string) {
		onStateLost(files, self, func(title, body string) {
			if notifier == nil {
				return
			}
			nctx, ncancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer ncancel()
			if _, err := notifier.Send(nctx, notify.Message{Source: self + "/state", Severity: string(manifest.SeverityCritical), Title: title, Body: body}); err != nil {
				log.Printf("state: notifying: %v", err)
			}
		}, cancel)
	}}).Run(ctx)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	var reload func() (string, error)
	if notifier != nil {
		reload = func() (string, error) { return reloadNotify(notifier, m, self, home) }
	}
	go watchReloadWithHealth(ctx, hup, reload, health)
	netLatest, closeNetProbe := startNetProbe(ctx, m, self, home)
	defer closeNetProbe()

	ln, err := listenRetry(ctx, addr)
	if err != nil {
		return err
	}
	log.Printf("hermes %s: host %s (%s), heartbeat pages and /healthz on %s for tailnet callers; no API", version, self, manifest.PlatformHAOS, ln.Addr())
	if o.ready != nil {
		o.ready <- ln.Addr().String()
	}
	env := probe.HAOSEnv(home)
	sdb, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("hermes: a devices check remembers nothing across a restart: %v", err)
	} else {
		defer sdb.Close()
	}
	setUpDevices(env.Devices, sdb, notifier, self)
	pages := &probe.Server{Source: w, Manifest: m, Self: self, Home: home, Online: probe.NewOnlineCache(ctx, nil).Get,
		Checks: probe.NewChecksCache(ctx, probe.ChecksFor(m.Hosts[self]), env, time.Minute).Lines, Extra: joinProblems(notifyProblems, readOnlyProblems, diskProblems, health.Problems), Notices: env.Devices.Notices, DeviceWindows: deviceWindowsOf(m.Hosts[self], sdb), Net: netLatest}
	mux := http.NewServeMux()
	mux.Handle("/", pages.Handler())
	mux.HandleFunc("GET /healthz", api.Healthz(self, version, w.Latest)) // what a deploy reads to confirm the release and manifest (docs/haos.md)
	hs := &http.Server{Handler: probe.TailnetOnly(mux), ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- hs.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = hs.Shutdown(sctx)
		if cause := context.Cause(ctx); errors.Is(cause, errStateLost) {
			return cause
		}
		return nil
	}
}

// haosSnapshot is a scan of a host whose Hermes sees no containers: the machine's own facts only.
func haosSnapshot(self string, signed time.Time, sha string, now time.Time) *catalog.Snapshot {
	s := &catalog.Snapshot{TakenAt: now.UTC(), Host: catalog.ReadHost("/proc", version)}
	s.Host.Name = self
	s.Host.ManifestSHA256 = sha
	if !signed.IsZero() {
		at := signed.UTC()
		s.Host.ManifestSigned = &at
	}
	return s
}
