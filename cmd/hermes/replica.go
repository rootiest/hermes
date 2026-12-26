// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// maxVolumeDB is the most a SQLite file read out of a Docker volume may be.
const maxVolumeDB = 256 << 20

// defaultReplicaEvery is how often a service with no stamp is snapshotted when its schedule is not an "every" one.
const defaultReplicaEvery = 5 * time.Minute

// replicaOwnerFor builds what this host snapshots for its fallbacks: the services whose replica block names it as the holder of the live data and is not off.
// SQLite data outside Docker volumes is snapshotted and files data outside them is served as a tree (volumes are M3d). A service with neither, or whose
// databases (or trees) share a name (they are fetched by name), is left out and reported in skipped.
func replicaOwnerFor(m *manifest.Manifest, self, home, out string, docker dockeract.API) (*replicate.Owner, []string) {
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
			name := path.Base(d.Path)
			if d.Mount != "" && docker == nil {
				skipped = append(skipped, fmt.Sprintf("%s: %s cannot be read here (no Docker)", id, d.Path))
				continue
			}
			if d.Volume != "" {
				if d.Kind == manifest.KindFiles && d.Path == "" {
					name = d.Volume
				}
				if docker == nil || d.Container == "" || (d.Kind != manifest.KindSQLite && d.Kind != manifest.KindFiles) {
					if d.Kind == manifest.KindSQLite || d.Kind == manifest.KindFiles {
						skipped = append(skipped, fmt.Sprintf("%s: the volume %s cannot be read here (no Docker, or no container named)", id, d.Volume))
					}
					continue
				}
			}
			switch {
			case d.Kind == manifest.KindSQLite && d.Volume != "":
				clash = clash || seenDB[name]
				seenDB[name] = true
				svc.Subjects = append(svc.Subjects, replicate.Subject{Name: name, Fetch: volumeFileFetch(docker, d)})
			case d.Kind == manifest.KindSQLite:
				clash = clash || seenDB[name]
				seenDB[name] = true
				svc.Subjects = append(svc.Subjects, replicate.Subject{Name: name, Src: filepath.Join(home, filepath.FromSlash(d.Path))})
			case d.Kind == manifest.KindFiles && d.Volume != "":
				clash = clash || seenTree[name]
				seenTree[name] = true
				svc.Trees = append(svc.Trees, replicate.TreeSubject{Name: name, Excludes: d.Exclude, Source: volumeTreeSource(docker, d, filepath.Join(out, id, "volumes", name), pauseRecordPath(out, d.Container))})
			case d.Kind == manifest.KindFiles && d.Mount != "":
				clash = clash || seenTree[name]
				seenTree[name] = true
				svc.Trees = append(svc.Trees, replicate.TreeSubject{Name: name, Excludes: d.Exclude, Source: mountTreeSource(docker, d, filepath.Join(out, id, "mounts", name), pauseRecordPath(out, d.Container))})
			case d.Kind == manifest.KindFiles:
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
func startReplicaOwner(ctx context.Context, m *manifest.Manifest, self, home, dockerSocket string) *replicate.Owner {
	out := filepath.Join(dataDir(), "replica-out")
	docker := dockeract.New(dockerSocket)
	resumePausedContainers(ctx, out, docker, log.Printf)
	o, skipped := replicaOwnerFor(m, self, home, out, docker)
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
		svc := replicate.FallbackService{Name: id, Mode: s.Replica.Mode, Every: defaultReplicaEvery, Owner: from,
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
				if d.Kind == manifest.KindFiles && d.Path == "" {
					name = d.Volume // the owner names a whole volume after it
				}
				if d.Standby == "" || d.Container == "" {
					continue // the manifest validates both for a replicated volume; this is only a guard
				}
			}
			standby := d.Path
			if d.Standby != "" {
				standby = d.Standby
			}
			standby = filepath.Join(home, filepath.FromSlash(standby))
			switch {
			case d.Kind == manifest.KindSQLite && !seen[name]:
				seen[name] = true
				svc.Subjects = append(svc.Subjects, replicate.FallbackSubject{Name: name, Standby: standby, Volatile: d.Volatile, InstallIgnore: d.InstallIgnore})
			case d.Kind == manifest.KindFiles && !seenTree[name]:
				seenTree[name] = true
				svc.Trees = append(svc.Trees, replicate.FallbackTree{Name: name, Standby: standby, Excludes: d.Exclude, IgnoreMode: d.IgnoreMode})
			}
		}
		if s.Replica.Install {
			svc.Install = standbyInstall(m, id, s, self, home, svc.Subjects)
		}
		if len(svc.Subjects) > 0 || len(svc.Trees) > 0 {
			services = append(services, svc)
		}
	}
	if len(services) == 0 {
		return nil
	}
	root := executor.DockerRoot{}
	return &replicate.Fallback{Services: services, Dir: filepath.Join(dataDir(), "replicas"), Logf: log.Printf,
		Killed:      func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil },
		RootHash:    func(ctx context.Context, p string) (string, error) { return rootHash(ctx, root, p) },
		RootReplace: func(ctx context.Context, src, dst string) error { return rootReplace(ctx, root, src, dst) },
		RootChown: func(ctx context.Context, dir string) error {
			return rootChown(ctx, root, dir, os.Getuid(), os.Getgid())
		}}
}

// standbyInstall is how this host installs a service's standby copies once Hermes does it instead of the old pull (docs/rollout/replication.md, the cutover): never
// while it is promoted, never over a running standby container, and around a stop and start when the service runs here live (ntfy on Atlas). A
// standby file that is not this user's (ntfy's user.db is root's) is replaced through the helper container.
func standbyInstall(m *manifest.Manifest, id string, s manifest.Service, self, home string, subjects []replicate.FallbackSubject) *replicate.StandbyInstall {
	in := &replicate.StandbyInstall{}
	// The host's promoted marker, and the marker of the group the service moves with when this host is one of that group's backups (docs/rollout/second-backup.md: a
	// later backup's copy in use must not be installed over either): a drill group has a marker of its own, and a drill promotion is a copy in use
	// all the same.
	var markers []string
	if marker := m.Hosts[self].PromotedMarker; marker != "" {
		markers = append(markers, marker)
	}
	if g := m.Membership(id).Group; g != "" {
		if slices.Contains(m.FailoverGroups[g].Backups, self) {
			if marker := m.GroupMarker(g); marker != "" && !slices.Contains(markers, marker) {
				markers = append(markers, marker)
			}
		}
	}
	if len(markers) > 0 {
		for i, marker := range markers {
			if !filepath.IsAbs(marker) {
				markers[i] = filepath.Join(home, marker)
			}
		}
		in.Promoted = func() bool {
			for _, marker := range markers {
				if _, err := os.Stat(marker); err == nil {
					return true
				}
			}
			return false
		}
	}
	if cs := s.StandbyContainers[self]; len(cs) > 0 {
		in.InUse = func(ctx context.Context) (bool, error) { return anyRunning(ctx, cs) }
	} else if g := m.Membership(id).Group; slices.Contains(m.FailoverGroups[g].Backups, self) && !slices.Contains(s.Live, self) {
		// a copy of the group that runs here is in use whatever the marker says: what it wrote is nowhere else
		in.InUse = func(ctx context.Context) (bool, error) {
			copies, err := fenceCopies(m, g, self, home, standbyDocker())(ctx)
			return slices.ContainsFunc(copies, func(c fence.Copy) bool { return c.Service == id }), err
		}
	}
	// A live service is stopped around the replace and started again (ntfy on Atlas, whose container reads the file). Not one with a standby container
	// here: its compose directory holds that container too (the hub's hub-support on Atlas, which must stay stopped unless Atlas is promoted, and is
	// what InUse guards), so starting the directory again started it, every time a changed generation was installed (found 2026-10-22: the standby
	// went stale because its own container was running), and the live part (hub-status) does not read the file.
	if slices.Contains(s.Live, self) && len(s.StandbyContainers[self]) == 0 {
		dir := filepath.Join(home, filepath.FromSlash(s.ComposeDir(self)))
		var c executor.DockerCompose
		in.Stop = func(ctx context.Context) error { return c.Stop(ctx, dir) }
		in.Start = func(ctx context.Context) error { return c.Up(ctx, dir) }
	}
	for _, sub := range subjects {
		if st, err := os.Stat(sub.Standby); err == nil {
			if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Getuid() {
				in.Root = true
			}
		}
	}
	log.Printf("hermes: replica %s: Hermes installs its standby copies here (the old pull is retired)%s", id, map[bool]string{true: ", through the helper container (root-owned)", false: ""}[in.Root])
	return in
}

// standbyDocker is the Docker this host looks for a group's copies in (a variable for the tests).
var standbyDocker = func() dockeract.API { return dockeract.New(dockeract.DefaultSocket) }

// anyRunning says whether one of the containers runs.
func anyRunning(ctx context.Context, names []string) (bool, error) {
	out, err := exec.CommandContext(ctx, "docker", "ps", "--format", "{{.Names}}").Output()
	if err != nil {
		return false, err
	}
	for _, n := range strings.Fields(string(out)) {
		if slices.Contains(names, n) {
			return true, nil
		}
	}
	return false, nil
}

// rootHash is the SHA-256 of a root-owned file, read by the helper container ("" when there is none).
func rootHash(ctx context.Context, root executor.Root, p string) (string, error) {
	out, err := os.MkdirTemp("", "hermes-hash-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(out)
	script := `if [ -e /d/` + shQuote(filepath.Base(p)) + ` ]; then sha256sum /d/` + shQuote(filepath.Base(p)) + ` | cut -d' ' -f1 > /o/sum; else : > /o/sum; fi; chmod 644 /o/sum`
	if err := root.Run(ctx, []executor.Mount{{Host: filepath.Dir(p), Container: "/d", ReadOnly: true}, {Host: out, Container: "/o"}}, script); err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(out, "sum"))
	return strings.TrimSpace(string(b)), err
}

// rootReplace puts src at dst through the helper container as the old pull did: beside dst, then renamed over it, with dst's owner and mode, and
// the database's -wal and -shm removed.
func rootReplace(ctx context.Context, root executor.Root, src, dst string) error {
	b := shQuote(filepath.Base(dst))
	script := `set -e; cd /d; own=root:root; mode=644; if [ -e ` + b + ` ]; then own=$(stat -c %u:%g ` + b + `); mode=$(stat -c %a ` + b + `); fi; ` +
		`cp /s/` + shQuote(filepath.Base(src)) + ` ` + b + `.hermes-new; chown "$own" ` + b + `.hermes-new; chmod "$mode" ` + b + `.hermes-new; ` +
		`mv -f ` + b + `.hermes-new ` + b + `; rm -f ` + b + `-wal ` + b + `-shm`
	return root.Run(ctx, []executor.Mount{{Host: filepath.Dir(src), Container: "/s", ReadOnly: true}, {Host: filepath.Dir(dst), Container: "/d"}}, script)
}

// rootChown hands a standby tree back to Hermes's user through the helper container, as the old pull did before syncing over it (a standby
// container that ran may have re-owned its data: Memos chowns to its own user).
func rootChown(ctx context.Context, root executor.Root, dir string, uid, gid int) error {
	return root.Run(ctx, []executor.Mount{{Host: dir, Container: "/d"}}, fmt.Sprintf("chown -R %d:%d /d", uid, gid))
}

// shQuote quotes s for sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// shadowSubjects lists what the fallback compares, named as replica_runs names it (a tree's name ends in "/"), with how often.
func shadowSubjects(f *replicate.Fallback, host string) []replicate.ShadowSubject {
	var out []replicate.ShadowSubject
	for _, s := range f.Services {
		base := replicate.ShadowSubject{Service: s.Name, Every: s.Every}
		if in := s.Install; in != nil { // Hermes fills this standby: it is judged by being refreshed, and deliberately left alone while promoted or killed
			base.Install, base.Host = true, host
			base.Quiet = func() bool { return (in.Promoted != nil && in.Promoted()) || (f.Killed != nil && f.Killed()) }
		}
		for _, d := range s.Subjects {
			sub := base
			sub.Subject = d.Name
			out = append(out, sub)
		}
		for _, t := range s.Trees {
			sub := base
			sub.Subject = t.Name + "/"
			out = append(out, sub)
		}
	}
	return out
}

// startReplicaFallback runs this host's fetching and comparing in the background until ctx ends and returns the drift findings of the shadow (a mismatch, a
// gap or a silence that lasts; nil when there is no shadow) and what closes it. Failing to open the state database is logged and the shadow is off: nothing
// else depends on it.
func startReplicaFallback(ctx context.Context, m *manifest.Manifest, self, home string) (drift func() []catalog.Drift, problems func(context.Context) []string, closeFn func()) {
	f := replicaFallbackFor(m, self, home)
	if f == nil {
		return nil, nil, func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("hermes: replica comparisons are off: %v", err)
		return nil, nil, func() {}
	}
	f.State = db
	f.Sign = replicaSigner(m, self)
	sctx, cancel := context.WithCancel(ctx)
	sh := &replicate.Shadow{State: db, Subjects: shadowSubjects(f, nicknameOf(m, self)), Started: time.Now(), Logf: log.Printf}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); f.Run(sctx) }()
	go func() { defer wg.Done(); sh.Run(sctx) }()
	for _, s := range f.Services {
		log.Printf("hermes: replica %s: %s, comparing %d database(s) and %d tree(s) with the old pull's copy, asking %s", s.Name, s.Mode, len(s.Subjects), len(s.Trees), s.OwnerURL)
	}
	drift = func() []catalog.Drift {
		var out []catalog.Drift
		for _, f := range sh.Findings() {
			out = append(out, catalog.Drift{Severity: catalog.Severity(f.Severity), Code: f.Code, Service: f.Service, Message: f.Message})
		}
		return out
	}
	problems = func(context.Context) []string { return sh.Problems() }
	return drift, problems, func() { cancel(); wg.Wait(); db.Close() }
}

// volumeFileFetch reads a SQLite file inside a Docker named volume through the archive endpoint of the container that has it mounted (the volume itself is
// root-only). The file is read again until two reads a moment apart agree, so a write in progress is not copied half done; the owner then snapshots the copy.
func volumeFileFetch(docker dockeract.API, d manifest.Data) func(ctx context.Context, dst string) error {
	return func(ctx context.Context, dst string) error {
		dest, err := docker.MountDest(ctx, d.Container, d.Volume)
		if err != nil {
			return err
		}
		file := path.Join(dest, d.Path)
		return replicate.StableCopy(ctx, func(ctx context.Context) ([]byte, error) {
			return docker.ReadFile(ctx, d.Container, file, maxVolumeDB)
		}, dst, 5, 300*time.Millisecond)
	}
}

// killSwitchSet says whether tasks.off is set (a variable for the tests): Hermes does not pause a container while it is.
var killSwitchSet = func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }

// pauseWindow is the longest a container is held paused for a copy: the archive is read within it or the copy is abandoned and the container thawed.
var pauseWindow = 60 * time.Second // (a variable for the tests)

// maxPausedArchive bounds what is copied out of a paused container (it is held in a scratch file until the container is thawed).
var maxPausedArchive int64 = 1 << 30 // (a variable for the tests)

// volumeTreeSource refreshes a scratch copy of a directory inside a Docker named volume, read through the container's archive endpoint, and returns it: the
// owner describes and serves that copy, never the volume. The copy is replaced as a whole, so a manifest is never made from a half-extracted one.
func volumeTreeSource(docker dockeract.API, d manifest.Data, scratch, recPath string) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		dest, err := docker.MountDest(ctx, d.Container, d.Volume)
		if err != nil {
			return "", err
		}
		dir := dest
		if d.Path != "" {
			dir = path.Join(dest, d.Path)
		}
		return archiveTree(ctx, docker, d, dir, scratch, recPath)
	}
}

// mountTreeSource is the same for a folder under the home directory that a container has bind-mounted (Portainer's data), root-only: Data.Mount says where.
func mountTreeSource(docker dockeract.API, d manifest.Data, scratch, recPath string) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		return archiveTree(ctx, docker, d, d.Mount, scratch, recPath)
	}
}

type pauseRecord struct {
	Container string    `json:"container"`
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
}

const pauseRecordPrefix = "paused-"

func pauseRecordPath(out, container string) string {
	if out == "" || container == "" {
		return ""
	}
	return filepath.Join(out, pauseRecordPrefix+filepath.Base(container)+".json")
}

func writePauseRecord(path string, rec pauseRecord) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".paused-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func readPauseRecord(path string) (pauseRecord, bool) {
	if path == "" {
		return pauseRecord{}, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return pauseRecord{}, false
	}
	var rec pauseRecord
	if err := json.Unmarshal(b, &rec); err != nil || rec.ID == "" || rec.Container == "" {
		return pauseRecord{}, false
	}
	return rec, true
}

// resumePausedContainers unpauses any container whose pause record was left behind when an earlier Hermes was killed before thawing it.
// A container with a different ID or no matching record is never touched, so a container paused by someone else stays paused.
func resumePausedContainers(ctx context.Context, out string, docker dockeract.API, logf func(string, ...any)) {
	if docker == nil || out == "" {
		return
	}
	ents, err := os.ReadDir(out)
	if err != nil {
		return
	}
	var files []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasPrefix(e.Name(), pauseRecordPrefix) && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, filepath.Join(out, e.Name()))
		}
	}
	if len(files) == 0 {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cs, err := docker.Containers(tctx)
	if err != nil {
		if logf != nil {
			logf("hermes: replica: checking paused containers: %v", err)
		}
		return
	}
	byName := make(map[string]dockeract.Container, len(cs))
	for _, c := range cs {
		byName[c.Name] = c
	}
	for _, p := range files {
		rec, ok := readPauseRecord(p)
		if !ok {
			_ = os.Remove(p)
			continue
		}
		c, found := byName[rec.Container]
		if !found || c.ID != rec.ID || c.State != "paused" {
			_ = os.Remove(p)
			continue
		}
		if err := docker.UnpauseContainer(tctx, rec.Container); err != nil {
			if logf != nil {
				logf("hermes: replica: resuming %s: %v", rec.Container, err)
			}
			continue
		}
		if logf != nil {
			logf("hermes: replica: resumed %s (left paused by an earlier run)", rec.Container)
		}
		_ = os.Remove(p)
	}
}

// recoverFailedPause checks whether Docker paused the container despite PauseContainer returning an error (for instance a timeout):
// if paused, it thaws it and removes the record; if not paused, it removes the record; if the state cannot be read, it keeps the record.
func recoverFailedPause(ctx context.Context, docker dockeract.API, name, containerID, recPath string, pauseErr error) error {
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer scancel()
	cs, err := docker.Containers(sctx)
	if err != nil {
		return fmt.Errorf("pausing %s: %w", name, pauseErr)
	}
	isPaused := false
	for _, c := range cs {
		if c.Name == name && (containerID == "" || c.ID == containerID) {
			isPaused = c.State == "paused"
		}
	}
	if isPaused {
		tctx, tcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer tcancel()
		if uerr := docker.UnpauseContainer(tctx, name); uerr != nil {
			return fmt.Errorf("pausing %s: %w (thawing it failed: %v)", name, pauseErr, uerr)
		}
	}
	if recPath != "" {
		_ = os.Remove(recPath)
	}
	return fmt.Errorf("pausing %s: %w", name, pauseErr)
}

// archiveTree extracts dir of d.Container into the scratch folder. With d.Pause the container is held paused only while its archive is copied to a file
// (never while it is extracted), and thawed on every path out, also when the copy failed or the context ended: a running container is paused, one that
// is not running has nothing to pause, and one that is already paused is touched only if Hermes's own pause record matches its container ID. The kill switch stops the pausing.
func archiveTree(ctx context.Context, docker dockeract.API, d manifest.Data, dir, scratch, recPath string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(scratch), 0o700); err != nil {
		return "", err
	}
	extract := func(r io.Reader) error {
		return replicate.ReplaceDir(scratch, func(tmp string) error {
			_, err := replicate.ExtractTar(r, tmp, replicate.ExtractLimits{})
			return err
		})
	}
	if !d.Pause {
		rc, err := docker.Archive(ctx, d.Container, dir)
		if err != nil {
			return "", err
		}
		defer rc.Close()
		return scratch, extract(rc)
	}
	tmp, err := os.CreateTemp(filepath.Dir(scratch), ".archive-*") // before the pause: nothing after the pause can fail before the copy starts
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	cs, err := docker.Containers(ctx)
	if err != nil {
		return "", err
	}
	paused, state, containerID := false, "", ""
	for _, c := range cs {
		if c.Name == d.Container {
			state, containerID = c.State, c.ID
		}
	}
	if state != "paused" && recPath != "" {
		_ = os.Remove(recPath)
	}
	if state == "paused" {
		rec, ok := readPauseRecord(recPath)
		if !ok || containerID == "" || rec.ID != containerID || rec.Container != d.Container {
			return "", fmt.Errorf("%s is already paused by something else: not touching it", d.Container)
		}
		if err := docker.UnpauseContainer(ctx, d.Container); err != nil {
			return "", fmt.Errorf("thawing %s: %w", d.Container, err)
		}
		_ = os.Remove(recPath)
		state = "running"
	}
	if state == "running" {
		if killSwitchSet() {
			return "", fmt.Errorf("the kill switch is set: %s is not paused for a copy", d.Container)
		}
		if recPath != "" && containerID != "" {
			if err := writePauseRecord(recPath, pauseRecord{Container: d.Container, ID: containerID, At: time.Now().UTC()}); err != nil {
				return "", fmt.Errorf("recording pause for %s: %w", d.Container, err)
			}
		}
		if err := docker.PauseContainer(ctx, d.Container); err != nil {
			return "", recoverFailedPause(ctx, docker, d.Container, containerID, recPath, err)
		}
		paused = true
	}
	thaw := func() error {
		if !paused {
			return nil
		}
		paused = false
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := docker.UnpauseContainer(tctx, d.Container); err != nil {
			return fmt.Errorf("thawing %s: %w", d.Container, err)
		}
		if recPath != "" {
			_ = os.Remove(recPath)
		}
		return nil
	}
	defer thaw() // also if something below panics
	cctx, cancel := context.WithTimeout(ctx, pauseWindow)
	rc, err := docker.Archive(cctx, d.Container, dir)
	if err == nil {
		var n int64
		n, err = io.Copy(tmp, io.LimitReader(rc, maxPausedArchive+1))
		if err == nil && n > maxPausedArchive {
			err = fmt.Errorf("the archive of %s is over %d bytes", dir, maxPausedArchive)
		}
		rc.Close()
	}
	cancel()
	if terr := thaw(); terr != nil {
		return "", terr
	}
	if err != nil {
		return "", err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	return scratch, extract(tmp)
}

// nicknameOf is a host's name in messages: its nickname, or its name in the manifest.
func nicknameOf(m *manifest.Manifest, host string) string {
	if n := m.Hosts[host].Nickname; n != "" {
		return n
	}
	return host
}
