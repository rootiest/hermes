// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// defaultReplicaEvery is how often a service with no stamp is snapshotted when its schedule is not an "every" one.
const defaultReplicaEvery = 5 * time.Minute

// replicaOwnerFor builds what this host snapshots for its fallbacks: the services whose replica block names it as the holder of the live data and is not off.
// SQLite data outside Docker volumes is snapshotted and files data outside them is served as a tree (volumes are M3d). A service with neither, or whose
// databases (or trees) share a name (they are fetched by name), is left out and reported in skipped.
func replicaOwnerFor(m *manifest.Manifest, self, home, out string) (*replicate.Owner, []string) {
	var services []replicate.OwnerService
	var skipped []string
	ids := make([]string, 0, len(m.Services))
	for id := range m.Services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := m.Services[id]
		from, to := s.ReplicaHosts()
		if s.Replica == nil || from != self || s.Replica.Mode == manifest.ModeOff {
			continue
		}
		svc := replicate.OwnerService{Name: id, To: to, Every: defaultReplicaEvery}
		if sc, err := schedule.Parse(s.Replica.Schedule); err == nil {
			if d, ok := sc.Every(); ok {
				svc.Every = d
			}
		}
		if s.Replica.Stamp != "" {
			svc.Stamp = filepath.Join(home, filepath.FromSlash(s.Replica.Stamp))
		}
		seenDB, seenTree := map[string]bool{}, map[string]bool{}
		clash := false
		for _, d := range s.Data {
			if d.Volume != "" {
				continue
			}
			name := path.Base(d.Path)
			switch d.Kind {
			case manifest.KindSQLite:
				clash = clash || seenDB[name]
				seenDB[name] = true
				svc.Subjects = append(svc.Subjects, replicate.Subject{Name: name, Src: filepath.Join(home, filepath.FromSlash(d.Path))})
			case manifest.KindFiles:
				clash = clash || seenTree[name]
				seenTree[name] = true
				svc.Trees = append(svc.Trees, replicate.TreeSubject{Name: name, Root: filepath.Join(home, filepath.FromSlash(d.Path)), Excludes: d.Exclude})
			}
		}
		switch {
		case clash:
			skipped = append(skipped, fmt.Sprintf("%s: two databases or two trees are called the same (they are fetched by name)", id))
		case len(svc.Subjects) == 0 && len(svc.Trees) == 0:
			skipped = append(skipped, fmt.Sprintf("%s: no SQLite or files data outside a Docker volume (volumes come in M3d)", id))
		default:
			services = append(services, svc)
		}
	}
	if len(services) == 0 {
		return nil, skipped
	}
	return &replicate.Owner{Services: services, Out: out, Logf: log.Printf}, skipped
}

// startReplicaOwner runs this host's snapshots in the background until ctx ends and returns what the API serves them with (nil when there is nothing to
// snapshot). A failure to start is logged: the heartbeat pages and the catalog never depend on it.
func startReplicaOwner(ctx context.Context, m *manifest.Manifest, self, home string) *replicate.Owner {
	o, skipped := replicaOwnerFor(m, self, home, filepath.Join(dataDir(), "replica-out"))
	for _, s := range skipped {
		log.Printf("hermes: replica %s", s)
	}
	if o == nil {
		return nil
	}
	if err := o.Start(); err != nil {
		log.Printf("hermes: replica snapshots are off: %v", err)
		return nil
	}
	go o.Run(ctx)
	for _, s := range o.Services {
		trigger := fmt.Sprintf("every %s", s.Every)
		if s.Stamp != "" {
			trigger = "when " + s.Stamp + " changes"
		}
		log.Printf("hermes: replica %s: snapshotting %d database(s) (%s) and serving %d tree(s) for %v", s.Name, len(s.Subjects), trigger, len(s.Trees), s.To)
	}
	return o
}

// replicaFallbackFor builds what this host fetches and compares: the services whose replica block lists it among the hosts that keep a copy and is not off.
// In M3b that is their SQLite data outside Docker volumes. Each is compared with the old pull's copy of the same file on this host (data.standby, default the
// owner's path, which the standby directory mirrors).
func replicaFallbackFor(m *manifest.Manifest, self, home string) *replicate.Fallback {
	var services []replicate.FallbackService
	ids := make([]string, 0, len(m.Services))
	for id := range m.Services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := m.Services[id]
		from, to := s.ReplicaHosts()
		if s.Replica == nil || from == "" || from == self || s.Replica.Mode == manifest.ModeOff {
			continue
		}
		mine := false
		for _, h := range to {
			mine = mine || h == self
		}
		if !mine {
			continue
		}
		svc := replicate.FallbackService{Name: id, Mode: s.Replica.Mode, Every: defaultReplicaEvery,
			OwnerURL: "http://" + net.JoinHostPort(m.Hosts[from].Tailnet, strconv.Itoa(api.DefaultPort))}
		if svc.Mode == "" {
			svc.Mode = manifest.ModeDryRun
		}
		if sc, err := schedule.Parse(s.Replica.Schedule); err == nil {
			if d, ok := sc.Every(); ok {
				svc.Every = d
			}
		}
		if s.Replica.InstalledStamp != "" {
			svc.InstalledStamp = filepath.Join(home, filepath.FromSlash(s.Replica.InstalledStamp))
		}
		if s.Replica.MaxGB > 0 {
			svc.MaxBytes = int64(s.Replica.MaxGB) << 30
		}
		seen, seenTree := map[string]bool{}, map[string]bool{}
		for _, d := range s.Data {
			name := path.Base(d.Path)
			if d.Volume != "" {
				continue
			}
			standby := d.Path
			if d.Standby != "" {
				standby = d.Standby
			}
			standby = filepath.Join(home, filepath.FromSlash(standby))
			switch {
			case d.Kind == manifest.KindSQLite && !seen[name]:
				seen[name] = true
				svc.Subjects = append(svc.Subjects, replicate.FallbackSubject{Name: name, Standby: standby, Volatile: d.Volatile})
			case d.Kind == manifest.KindFiles && !seenTree[name]:
				seenTree[name] = true
				svc.Trees = append(svc.Trees, replicate.FallbackTree{Name: name, Standby: standby, Excludes: d.Exclude})
			}
		}
		if len(svc.Subjects) > 0 || len(svc.Trees) > 0 {
			services = append(services, svc)
		}
	}
	if len(services) == 0 {
		return nil
	}
	return &replicate.Fallback{Services: services, Dir: filepath.Join(dataDir(), "replicas"), Logf: log.Printf,
		Killed: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }}
}

// startReplicaFallback runs this host's fetching and comparing in the background until ctx ends and returns what closes it. Failing to open the state database
// is logged and the shadow is off: nothing else depends on it.
func startReplicaFallback(ctx context.Context, m *manifest.Manifest, self, home string) func() {
	f := replicaFallbackFor(m, self, home)
	if f == nil {
		return func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("hermes: replica comparisons are off: %v", err)
		return func() {}
	}
	f.State = db
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { f.Run(sctx); close(done) }()
	for _, s := range f.Services {
		log.Printf("hermes: replica %s: %s, comparing %d database(s) and %d tree(s) with the old pull's copy, asking %s", s.Name, s.Mode, len(s.Subjects), len(s.Trees), s.OwnerURL)
	}
	return func() { cancel(); <-done; db.Close() }
}
