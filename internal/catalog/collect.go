// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// Options configure a scan.
type Options struct {
	Self      string                   // this host's name in the manifest ("" if unknown)
	Home      string                   // the home directory Compose paths in the manifest are relative to
	Manifest  *manifest.Manifest       // may be nil: the catalog then reports everything as undeclared
	Proc      string                   // /proc, overridable for tests
	Version   string                   // Hermes version
	Signed    time.Time                // when the manifest was signed (zero: not signed)
	SHA256    string                   // the manifest file's hash
	Memory    bool                     // also read each running container's memory use (one Engine call per container)
	Units     []string                 // systemd units to report the state of
	UnitState func(name string) string // state of a unit; default runs `systemctl is-active` (overridable for tests)
	Now       func() time.Time
}

// Compose labels set by `docker compose`.
const (
	labelProject = "com.docker.compose.project"
	labelDir     = "com.docker.compose.project.working_dir"
	labelService = "com.docker.compose.service"
	labelFiles   = "com.docker.compose.project.config_files"
)

// A CI job container or a one-off helper: it comes and goes and is never part of an inventory.
var ephemeralRE = regexp.MustCompile(`^/?(GITEA-ACTIONS-|job-)`)

// Collect scans Docker and the host and returns a snapshot merged with the manifest.
func Collect(ctx context.Context, d *Docker, o Options) (*Snapshot, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Proc == "" {
		o.Proc = "/proc"
	}
	ids, err := d.ContainerIDs(ctx)
	if err != nil {
		return nil, err
	}

	// Inspect every container (and read memory for running ones) with a small amount of concurrency.
	type result struct {
		insp *dockerInspect
		mem  uint64
	}
	results := make([]result, len(ids))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	var firstErr error
	var mu sync.Mutex
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			insp, err := d.inspect(ctx, id)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			results[i].insp = insp
			if o.Memory && insp.State.Status == "running" {
				results[i].mem, _ = d.memory(ctx, id) // best effort: a container that exits mid-scan has no stats
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	snap := &Snapshot{TakenAt: o.Now().UTC(), Host: ReadHost(o.Proc, o.Version)}
	snap.Host.Name = o.Self
	snap.Host.ManifestSHA256 = o.SHA256
	if !o.Signed.IsZero() {
		at := o.Signed.UTC()
		snap.Host.ManifestSigned = &at
	}
	snap.Host.DockerVersion, _ = d.Version(ctx)
	if len(o.Units) > 0 {
		state := o.UnitState
		if state == nil {
			state = systemctlIsActive
		}
		for _, u := range o.Units {
			snap.Units = append(snap.Units, Unit{Name: u, State: state(u)})
		}
	}

	inUse := make([]string, 0, len(results))
	for _, r := range results {
		if r.insp != nil {
			inUse = append(inUse, r.insp.Image)
		}
	}
	digests, _ := d.RepoDigests(ctx, inUse) // best effort: without them a peer cannot pull exactly this image, and says so
	byKey := map[string]*Service{}
	var order []string
	inspOf := map[string]*dockerInspect{} // by container name, to find a parked container's compose service and files
	for _, r := range results {
		if r.insp == nil {
			continue
		}
		c := toContainer(r.insp, r.mem)
		c.ImageDigests = digests[c.ImageID]
		inspOf[c.Name] = r.insp
		key, svc := serviceFor(r.insp)
		s, ok := byKey[key]
		if !ok {
			s = &svc
			byKey[key] = s
			order = append(order, key)
		}
		s.Containers = append(s.Containers, c)
	}

	for _, key := range order {
		s := byKey[key]
		sort.Slice(s.Containers, func(i, j int) bool { return s.Containers[i].Name < s.Containers[j].Name })
		mergeManifest(s, o)
		if s.Role == RoleStandby {
			pinParked(s, inspOf)
		}
		snap.Services = append(snap.Services, *s)
	}
	sort.Slice(snap.Services, func(i, j int) bool { return snap.Services[i].ID < snap.Services[j].ID })
	snap.Runners = runnersFor(ctx, snap, o)
	return snap, nil
}

// serviceFor groups a container: by Compose project when it has one, otherwise on its own.
func serviceFor(i *dockerInspect) (string, Service) {
	if p := i.Config.Labels[labelProject]; p != "" {
		return "compose:" + p + "@" + i.Config.Labels[labelDir], Service{ID: p, Compose: true, Dir: i.Config.Labels[labelDir]}
	}
	name := strings.TrimPrefix(i.Name, "/")
	return "container:" + name, Service{ID: name}
}

// mergeManifest marks a service declared when a manifest service's Compose directory for this host matches its working directory.
// Several manifest services can name the same relative directory on different hosts (every host has docker/act-runner), so a match
// that belongs on this host (owner, live or standby) wins over one that does not.
func mergeManifest(s *Service, o Options) {
	if o.Manifest == nil || !s.Compose {
		return
	}
	var bestID string
	var best manifest.Service
	var bestRole string
	for _, id := range sortedIDs(o.Manifest.Services) {
		ms := o.Manifest.Services[id]
		if composePath(o.Home, ms.ComposeDir(o.Self)) != s.Dir {
			continue
		}
		role := RoleOn(ms, o.Self)
		if bestID == "" || (bestRole == RoleUnexpected && role != RoleUnexpected) {
			bestID, best, bestRole = id, ms, role
		}
	}
	if bestID == "" {
		return
	}
	s.ID, s.Declared, s.Role = bestID, true, bestRole
	s.Name, s.Group, s.Criticality = best.Name, best.Group, best.Criticality
	if best.Edge != nil {
		s.Hostnames = best.Edge.Hostnames
	}
	s.Logo, s.Icons = best.Logo, best.Icons
}

// pinParked reports, for each stopped container of a standby, the image its compose file pins rather than the container's own (hermes #350): the
// parked container was created once and is not recreated while it is stopped, but a promotion's compose up recreates it from the file, so its
// own image is only what it was created with. The container's own image is kept in ContainerImage when the two differ. A compose file that
// cannot be read, or names the image through a variable, leaves the container's image as it is.
func pinParked(s *Service, inspOf map[string]*dockerInspect) {
	for i := range s.Containers {
		c := &s.Containers[i]
		insp := inspOf[c.Name]
		if c.Running() || c.Ephemeral || insp == nil {
			continue
		}
		svc := insp.Config.Labels[labelService]
		if svc == "" || s.Dir == "" {
			continue
		}
		var files []string
		for _, f := range strings.Split(insp.Config.Labels[labelFiles], ",") {
			if f = strings.TrimSpace(f); f != "" {
				files = append(files, f)
			}
		}
		_, pinned, err := update.ImageAt(s.Dir, svc, files)
		if err != nil || pinned == "" || pinned == c.Image {
			continue
		}
		c.ContainerImage, c.Image = c.Image, pinned
	}
}

// composePath resolves a manifest Compose directory: absolute paths stand, relative ones are under the home directory.
func composePath(home, dir string) string {
	if filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(home, dir)
}

func sortedIDs(m map[string]manifest.Service) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Roles of a declared service on this host.
const (
	RoleOwner      = "owner"      // this host is the service's home
	RoleStandby    = "standby"    // this host is one of its fallbacks
	RoleLive       = "live"       // it runs here and elsewhere at the same time
	RoleUnexpected = "unexpected" // neither: the service has no business on this host
)

// RoleOn reports what host self is to the service, from the manifest alone (placement changes arrive with the controller).
func RoleOn(s manifest.Service, self string) string {
	switch {
	case self == "":
		return ""
	case s.Home == self:
		return RoleOwner
	case contains(s.Live, self):
		return RoleLive
	case contains(s.Fallbacks, self):
		return RoleStandby
	}
	return RoleUnexpected
}

func contains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

func toContainer(i *dockerInspect, mem uint64) Container {
	c := Container{
		Name:        strings.TrimPrefix(i.Name, "/"),
		Image:       i.Config.Image,
		ImageID:     i.Image,
		State:       i.State.Status,
		Restart:     i.HostConfig.RestartPolicy.Name,
		MemBytes:    mem,
		Privileged:  i.HostConfig.Privileged,
		Ephemeral:   ephemeralRE.MatchString(i.Name),
		ExitCode:    i.State.ExitCode,
		NetworkMode: i.HostConfig.NetworkMode,
		Heartbeat:   i.Config.Labels["rootiest.heartbeat"],
	}
	if c.Restart == "" {
		c.Restart = "no"
	}
	if i.HostConfig.Memory > 0 {
		c.MemLimit = uint64(i.HostConfig.Memory)
	}
	if i.State.Health != nil {
		c.Health = i.State.Health.Status
	}
	if t, err := time.Parse(time.RFC3339Nano, i.State.StartedAt); err == nil && !t.IsZero() && t.Year() > 1 {
		c.StartedAt = &t
	}
	for _, m := range i.Mounts {
		if m.Source == DefaultSocket || m.Source == "/run/docker.sock" {
			c.DockerSocket = true
		}
	}
	for n := range i.NetworkSettings.Networks {
		c.Networks = append(c.Networks, n)
	}
	sort.Strings(c.Networks)
	for spec, binds := range i.HostConfig.PortBindings {
		cp, proto, _ := strings.Cut(spec, "/")
		cport, _ := strconv.Atoi(cp)
		for _, b := range binds {
			hp, _ := strconv.Atoi(b.HostPort)
			c.Ports = append(c.Ports, Port{
				HostIP: b.HostIP, HostPort: hp, ContainerPort: cport, Proto: proto,
				Public: b.HostIP == "" || b.HostIP == "0.0.0.0" || b.HostIP == "::",
			})
		}
	}
	sort.Slice(c.Ports, func(a, b int) bool {
		if c.Ports[a].HostPort != c.Ports[b].HostPort {
			return c.Ports[a].HostPort < c.Ports[b].HostPort
		}
		return c.Ports[a].HostIP < c.Ports[b].HostIP
	})
	return c
}

// systemctlIsActive asks systemd for a unit's state ("active", "inactive", "failed", ...). It needs no privileges.
func systemctlIsActive(unit string) string {
	out, _ := exec.Command("systemctl", "is-active", unit).Output() // a non-zero exit still prints the state
	if st := strings.TrimSpace(string(out)); st != "" {
		return st
	}
	return "unknown"
}

// runnersFor finds CI runners Gitea has not heard from, on the host where a declared service with runner_db has a running container named
// gitea (the database is only read where Gitea runs, and not while it is stopped).
func runnersFor(ctx context.Context, snap *Snapshot, o Options) []Runner {
	if o.Manifest == nil {
		return nil
	}
	for _, s := range snap.Services {
		if !s.Declared {
			continue
		}
		ms := o.Manifest.Services[s.ID]
		if ms.RunnerDB == "" {
			continue
		}
		for _, c := range s.Containers {
			if c.Name == "gitea" && c.Running() {
				return cachedOfflineRunners(ctx, composePath(o.Home, ms.RunnerDB), o.Now())
			}
		}
	}
	return nil
}
