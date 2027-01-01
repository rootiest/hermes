// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/backupjob"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/edgedns"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/probe"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

type runOptions struct {
	manifest string
	host     string
	docker   string
	listen   string
	tsSocket string
	interval time.Duration
}

func runDaemonCmd(args []string, stdout, stderr io.Writer) int {
	var o runOptions
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.manifest, "manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	fs.StringVar(&o.host, "host", "", "this host's name in the manifest (default: found from the tailnet address)")
	fs.StringVar(&o.docker, "docker", catalog.DefaultSocket, "Docker socket")
	fs.StringVar(&o.listen, "listen", "", "address to serve on (default: this host's tailnet address, port "+strconv.Itoa(api.DefaultPort)+")")
	fs.StringVar(&o.tsSocket, "tailscale-socket", api.DefaultTailscaleSocket, "tailscaled local API socket (used when the manifest has an access block)")
	fs.DurationVar(&o.interval, "interval", 15*time.Second, "time between scans (Docker events trigger one sooner)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runDaemon(ctx, o, nil); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	return 0
}

// runDaemon serves until ctx ends. ready, if not nil, receives the address once the API is listening.
func runDaemon(ctx context.Context, o runOptions, ready chan<- string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if o.manifest == "" {
		if o.manifest = defaultManifestPath(); o.manifest == "" {
			return fmt.Errorf("no manifest found (looked in %v); use --manifest", manifestSearch())
		}
	}
	m, trusted, err := loadManifestNote(o.manifest)
	if err != nil {
		return err
	}
	log.Printf("hermes: %s", trusted)
	signed := manifestSignedAt(o.manifest)
	manifestSHA := fileSHA256(o.manifest)
	if err := m.Validate(); err != nil {
		return fmt.Errorf("%s is not valid: %w", o.manifest, err)
	}
	self := o.host
	if self == "" {
		if self = catalog.Self(m); self == "" {
			return errors.New("this host's tailnet address is not in the manifest; use --host to say which host this is")
		}
	}
	if _, ok := m.Hosts[self]; !ok {
		return fmt.Errorf("host %q is not in the manifest", self)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if m.Hosts[self].HAOS() { // a Home Assistant OS add-on: heartbeat pages, notify and the netprobe only (docs/haos.md)
		return runHAOS(ctx, m, self, home, haosOptions{listen: o.listen, interval: o.interval, signed: signed, sha256: manifestSHA, ready: ready})
	}
	addr := o.listen
	if addr == "" {
		addr = net.JoinHostPort(m.Hosts[self].Tailnet, strconv.Itoa(api.DefaultPort))
	}

	health := newDaemonHealth()
	readOnlyProblems := startReadOnlyWatch(ctx, m, self, home)
	diskProblems := startDiskErrorsWatch(ctx, m, self, home)
	iconsDrift, iconsStatus, closeIcons := startIcons(ctx, m, self, home, o.docker)
	defer closeIcons()
	replicaOwner := startReplicaOwner(ctx, m, self, home, o.docker)
	replicaDrift, replicaProblems, closeReplica := startReplicaFallback(ctx, m, self, home)
	defer closeReplica()
	// set once the notifier is up; the watchers started before it look it up when they send
	var notifyWarn atomic.Pointer[func(source, title, body string)]
	standbyDrift, closeStandby := startStandbyWatch(ctx, m, self, home, func(title, body string) {
		if f := notifyWarn.Load(); f != nil {
			(*f)("standby", title, body)
		}
	})
	defer closeStandby()
	// the update task's last run, when the host has one (hermes #278): one info finding per service it would update or did not
	updateDrift := func() []catalog.Drift {
		if f := updateFindings.Load(); f != nil {
			return (*f)()
		}
		return nil
	}
	var notifyNotice atomic.Pointer[func(source, title, body string)]
	composeDrift := startComposeWatch(ctx, m, self, home, func(title, body string) {
		if f := notifyNotice.Load(); f != nil {
			(*f)("compose", title, body)
		}
	})

	hubDrift := startCatalogWatch(ctx, m, self, home, func(title, body string) {
		if f := notifyNotice.Load(); f != nil {
			(*f)("catalog", title, body)
		}
	})

	docker := catalog.NewDocker(o.docker)
	w := &catalog.Watcher{
		Manifest: m, Self: self, Interval: o.interval, Events: docker.Events, ExtraDrift: joinDrift(iconsDrift, replicaDrift, standbyDrift, updateDrift, composeDrift, hubDrift),
		Scan: func(ctx context.Context) (*catalog.Snapshot, error) {
			ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			return catalog.Collect(ctx, docker, catalog.Options{Self: self, Home: home, Manifest: m, Version: version, Signed: signed, SHA256: manifestSHA, Memory: true, Units: m.Hosts[self].Units})
		},
	}
	go w.Run(ctx)
	tasksStatus, tasksProblems, tasksNotices, closeTasks := startTasks(ctx, m, self, o.docker, w.Latest)
	defer closeTasks()
	closeResume := startUpdateResume(ctx, m, self, home) // an update a crash or a reboot cut off is carried on
	defer func() { closeResume(time.Now().Add(updateGrace)) }()
	notifier, notifyProblems, closeNotify := startNotify(ctx, m, self, home)
	defer closeNotify()
	if notifier != nil {
		send := func(source, title, body string) {
			if _, err := notifier.Send(context.Background(), notify.Message{Source: self + "/" + source, Severity: string(manifest.SeverityWarn), Title: title, Body: body}); err != nil {
				log.Printf("%s: notifying: %v", source, err)
			}
		}
		notifyWarn.Store(&send)
		sendNotice := func(source, title, body string) {
			if _, err := notifier.Send(context.Background(), notify.Message{Source: self + "/" + source, Severity: string(manifest.SeverityNotice), Title: title, Body: body}); err != nil {
				log.Printf("%s: notifying: %v", source, err)
			}
		}
		notifyNotice.Store(&sendNotice)
		sendTask := func(ctx context.Context, severity, title, body string) error {
			_, err := notifier.Send(ctx, notify.Message{Source: self + "/update", Severity: severity, Title: title, Body: body})
			return err
		}
		taskNotice.Store(&sendTask)
		sendRoute := digestSender(notifier, self)
		taskRouteSend.Store(&sendRoute)
		sendProvider := providerNoticeSender(notifier, self)
		providerNoticeSend.Store(&sendProvider)
	}
	closeAlive := startAliveWatch(ctx, m, self, notifier) // a host that came back from an unclean stop says so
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
	placementStatus, closePlacement := startPlacement(ctx, m, self, home)
	defer closePlacement()
	closeShadow := startShadow(ctx, m, self, home)
	defer closeShadow()
	recv, closeReceiver := startReceiver(ctx, m, self, home)
	defer closeReceiver()
	act, closeActor := startActor(notifier)
	defer closeActor()
	// SIGHUP reads the notify secrets and host key again (it would otherwise end the process)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	var reload func() (string, error)
	if notifier != nil {
		reload = func() (string, error) { return reloadNotify(notifier, m, self, home) }
	}
	go watchReloadWithHealth(ctx, hup, reload, health)

	var auth api.Authorizer = api.NewAllowlist(m)
	authMode := "allowlist of the manifest's host and device addresses"
	if m.Access != nil {
		auth = api.NewTailscaleAuth(m, api.NewLocalClient(o.tsSocket).WhoIs)
		authMode = fmt.Sprintf("Tailscale identity (hosts tagged %s, devices owned by %s), failing closed", m.Access.Tag, m.Access.Owner)
	}
	srv := &api.Server{
		Self: self, Manifest: m, Watcher: w, Version: version, Auth: auth,
		Fleet: &api.Fleet{Self: self, Manifest: m, Local: w.Latest}, Tasks: tasksStatus, Icons: iconsStatus, Placement: placementStatus,
	}
	if replicaOwner != nil { // a nil *Owner in the interface would not be nil
		srv.Replica = replicaOwner
		srv.Snapshot = replicaOwner
	}
	if notifier != nil { // nor a nil *Engine
		srv.Notify = notifier
	}
	if c := newStatusCommander(m, self, home); c != nil { // a nil *statusCommander in the interface would not be nil
		c.engine = notifier
		srv.StatusCommand = c
	}
	if m.StatusPage != nil {
		srv.StatusToken = statusTokenCheck(m, self, home)
		if slices.Contains(m.StatusPage.Hosts, self) {
			srv.StatusRelay = statusRelayer{m: m, self: self, home: home}
		}
	}
	srv.History = func(ctx context.Context, since time.Time) (any, error) { // the weekly digest's view of this host (docs/digest.md)
		return collectHistory(ctx, defaultStatePath(), self, since, time.Now(), currentProblems())
	}
	if n := m.ProviderNotices; n != nil && slices.Contains(n.Hosts, self) {
		srv.ProviderNotices = func(ctx context.Context) (any, error) { return localProviderNotices(ctx) }
	}
	srv.Reach = failover.TailscalePing // the second opinion other hosts may ask for (docs/rollout/failover.md, M4d)
	srv.EdgeCheck = edgedns.Serves     // and a witness's view of a live target's edge (docs/flip.md, step 2)
	srv.GroupCheck = edgedns.Answers   // and of a failover group's home (step 4)
	lender := newLender(m, self)
	if lender != nil { // a nil *Lender in the interface would not be nil
		srv.Lend = lender
	}
	closeDrills := startDrills(ctx, m, self, home, notifier, lender)
	defer closeDrills()
	closeLive := startLive(ctx, m, self, home, notifier, lender, health)
	defer closeLive()
	closeEdgeLive := startEdgeLive(ctx, m, self, home, notifier, health)
	defer closeEdgeLive()
	netLatest, closeNetProbe := startNetProbe(ctx, m, self, home) // the connectivity probe (docs/netprobe.md)
	defer closeNetProbe()
	closeFence := startFence(ctx, m, self, home, dockeract.New(dockeract.DefaultSocket), notifier)
	defer closeFence()
	closeSelfFence := startSelfFence(ctx, m, self, home, dockeract.New(dockeract.DefaultSocket), notifier)
	defer closeSelfFence()
	if recv != nil { // nor a nil *receiver
		srv.Receive = recv
		srv.Quiesce = recv
	}
	srv.ComposeHashes = composeHashes(m, self, home) // what the backups compare their compose with (docs/rollout/second-backup.md, "Compose drift")
	srv.Holds = holdKeeper{m: m, self: self}         // the other deciders of a group this host decides read and set its hold (docs/rollout/second-backup.md)
	if len(update.ScopeOf(m, self).Groups) > 0 {
		srv.Moves = movesOf(m, self, func() (*state.DB, error) { return state.Open(defaultStatePath()) }) // what a backup asks when it syncs by hand
	}
	if backupOfAny(m, self) {
		srv.Sync = daemonSyncer{m: m, self: self, home: home}
	}
	pairs := realPairAgent(m, self, home, nil)
	if pairHost(m, self) {
		srv.Pair = pairs // the other copies of a live pair ask for their part of its update (hermes #310)
	}
	if act != nil { // nor a nil *actor
		srv.Act = act
	}
	// a host the last deploy did not reach says so on /problems once it has been behind a peer for half an hour
	behind := &behindWatch{self: self, version: version, signed: signed, collect: srv.Fleet.Collect, now: time.Now}
	go behind.run(ctx, 5*time.Minute)
	closePage, err := startRelease(ctx, m, self, o.manifest, srv, notifier)
	if err != nil {
		return err
	}
	defer closePage()
	srv.Signed = &hostkey.Verifier{Self: self, Keys: m.HostPublicKeys}
	srv.RequireSignedReads = m.Hosts[self].RequireSignedReads
	srv.HostKeys = func(h string) bool { return len(m.Hosts[h].Keys) > 0 }
	ln, err := listenRetry(ctx, addr)
	if err != nil {
		return err
	}
	log.Printf("hermes %s: host %s, serving on %s", version, self, ln.Addr())
	log.Printf("hermes: callers are identified by the %s", authMode)
	if ready != nil {
		ready <- ln.Addr().String()
	}
	var hostProblems func(context.Context) []string // what /problems says, for a window that closes itself after a reboot
	var hostChecks func() []string                  // and which of its component checks are not up; nil: it has none
	if port := m.Hosts[self].HeartbeatPort; port > 0 {
		// The heartbeat pages the status page reads (docs/rollout/heartbeat.md): unauthenticated and tailnet-only, like the heartbeat they replace.
		hln, err := listenRetry(ctx, net.JoinHostPort(m.Hosts[self].Tailnet, strconv.Itoa(port)))
		if err != nil {
			return err
		}
		var reports []probe.BackupReport
		for _, b := range m.Hosts[self].Backups {
			p := b.Report
			if !filepath.IsAbs(p) {
				p = filepath.Join(home, p)
			}
			reports = append(reports, probe.BackupReport{ID: b.ID, Path: p})
		}
		// a backup of a failover group also publishes the group's moving backups, from where its own job writes them while it serves the group
		for _, r := range backupjob.Published(m, self, home) {
			reports = append(reports, probe.BackupReport{ID: r.ID, Path: r.Path})
		}
		backups := probe.NewBackups(reports)
		backups.Copy = filepath.Join(dataDir(), "restic-copy.json") // written over ssh by deploy/restic/copy/copy.sh
		planned := &probe.Planned{Manifest: m, Self: self, DataDir: dataDir(), MaintenanceFile: defaultMaintenancePath(),
			Snapshot: func() *catalog.Snapshot {
				if v := w.Latest(); v != nil {
					return v.Snapshot
				}
				return nil
			}}
		var owners func() map[string]string // the recorded owner of each failover group, for /problems
		var updates, deciders func(context.Context) []string
		if pdb, err := state.Open(defaultStatePath()); err != nil {
			log.Printf("hermes: /maintenance lists no plans: %v", err)
		} else {
			planned.DB = pdb
			defer pdb.Close()
			updates = updateProblems(m, self, pdb)
			deciders = deciderProblems(m, self, pdb, time.Now(), time.Now)
			owners = func() map[string]string {
				out := map[string]string{}
				ps, err := pdb.Placements(context.Background())
				if err != nil {
					return out
				}
				for g, p := range ps {
					out[g] = p.Owner
				}
				return out
			}
		}
		env := probe.DefaultEnv(home)
		setUpDevices(env.Devices, planned.DB, notifier, self)
		specs := probe.ChecksFor(m.Hosts[self])
		checks := probe.NewChecksCache(ctx, specs, env, time.Minute)
		if len(specs) > 0 {
			hostChecks = openChecks(checks.Lines)
		}
		pages := &probe.Server{Source: w, Manifest: m, Self: self, Home: home, Online: probe.NewOnlineCache(ctx, nil).Get, Backups: backups,
			Checks: checks.Lines, Extra: joinProblems(tasksProblems, updates, deciders, notifyProblems, behind.Problems, replicaProblems, readOnlyProblems, diskProblems, health.Problems), Planned: planned.Lines, Notices: joinProblems(tasksNotices, env.Devices.Notices), Owners: owners, Net: netLatest}
		hostProblems = pages.Problems
		historyProblems.Store(&hostProblems)
		hh := &http.Server{Handler: pages.Handler(), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = hh.Serve(hln) }()
		defer hh.Close()
		log.Printf("hermes: heartbeat pages on %s", hln.Addr())
	}
	reboots, plans := newRebootWatch(o.manifest, hostProblems, hostChecks), newPlanWatch(o.manifest)
	go func() {
		plans.tick()        // first: a window it opens now was not open when the host rebooted
		go reboots.run(ctx) // a window opened with --until-reboot closes once the host is back and healthy
		plans.run(ctx)      // and a planned one opens when its time comes
	}()
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- hs.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// the tasks first, while the API, the notifier and the heartbeat pages still serve: an update in progress finishes its service (it may take
		// minutes, inside the unit's TimeoutStopSec), and its run is recorded and reported (hermes #366). So does one it carries on after its start,
		// the part of a pair's update that another host asked for, and a promotion or a failback: the home of a failback fetches its data from this
		// API (liveGrace).
		endPlans(time.Now().Add(updateGrace), &pairs.gate, closeTasks, closeResume, closeLive)
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
		if cause := context.Cause(ctx); errors.Is(cause, errStateLost) {
			return cause // the deferred closes write the database's WAL back; the service restarts
		}
		return nil
	}
}

// stateWatchEvery is how often the daemon looks for its state database having lost its files (a test shortens it).
var stateWatchEvery = state.WatchdogEvery

// errStateLost ends the daemon when its state database has lost its files (state.Watchdog): it exits, which closes the database cleanly (the WAL it
// holds is written back into state.db), and the unit's Restart=always starts it again on the file that is on disk.
var errStateLost = errors.New("the state database's files were deleted under the daemon")

// onStateLost tells the owner and ends the daemon.
func onStateLost(files []string, self string, send func(title, body string), end func(error)) {
	log.Printf("state: files of the state database are open here but no longer on disk (%s): what this daemon writes is not reaching state.db. Shutting down so the service restarts on the file that is there", strings.Join(files, ", "))
	send(self+"'s state database lost its files; Hermes is restarting",
		fmt.Sprintf("%s's Hermes held %s open although they were deleted, so plans, events and notifications were not being saved to state.db. It is restarting (a clean shutdown writes what it held back into the database); nothing is needed unless it happens again, and then it needs looking at.", self, strings.Join(files, ", ")))
	end(errStateLost)
}

// listenRetry binds addr, retrying while the address does not exist yet: at boot the tailnet address can appear after Hermes starts
// (the same problem net.ipv4.ip_nonlocal_bind solves for containers). Scanning and everything else is already running meanwhile.
func listenRetry(ctx context.Context, addr string) (net.Listener, error) {
	logged := false
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			return ln, nil
		}
		if !logged {
			log.Printf("cannot listen on %s yet (%v); retrying", addr, err)
			logged = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// joinDrift makes one source of extra drift findings of several (a nil one is skipped).
func joinDrift(sources ...func() []catalog.Drift) func() []catalog.Drift {
	return func() []catalog.Drift {
		var out []catalog.Drift
		for _, f := range sources {
			if f != nil {
				out = append(out, f()...)
			}
		}
		return out
	}
}
