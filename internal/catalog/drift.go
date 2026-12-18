// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"

	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Severity of a drift finding.
type Severity string

const (
	Info  Severity = "info"
	Warn  Severity = "warn"
	Error Severity = "error"
)

// Drift is one difference between what the manifest says and what runs, or an exposure worth a look.
type Drift struct {
	Severity  Severity `json:"severity"`
	Code      string   `json:"code"` // stable identifier, safe to match on
	Service   string   `json:"service,omitempty"`
	Container string   `json:"container,omitempty"`
	Message   string   `json:"message"`
}

// Drifts compares a snapshot with the manifest, from the point of view of host self. Without a manifest only the exposure checks run.
// Ephemeral containers (CI jobs) are ignored.
func Drifts(snap *Snapshot, m *manifest.Manifest, self string) []Drift {
	var out []Drift
	add := func(sev Severity, code, service, container, format string, a ...any) {
		out = append(out, Drift{Severity: sev, Code: code, Service: service, Container: container, Message: fmt.Sprintf(format, a...)})
	}

	seen := map[string]bool{}
	for _, s := range snap.Services {
		seen[s.ID] = true
		var ms *manifest.Service
		if m != nil && s.Declared {
			v := m.Services[s.ID]
			ms = &v
		}
		live := liveContainers(s)
		if len(live) == 0 {
			continue
		}

		switch {
		case m != nil && !s.Declared && s.Compose && len(runningOf(s)) > 0:
			add(Warn, "undeclared-service", s.ID, "", "Compose project %q (%s) is running but is not in the manifest", s.ID, s.Dir)
		case m != nil && !s.Compose && len(runningOf(s)) > 0:
			add(Info, "unmanaged-container", s.ID, "", "container %q is not part of a Compose project", s.ID)
		}

		if ms != nil {
			switch s.Role {
			case RoleUnexpected:
				if len(runningOf(s)) > 0 {
					add(Warn, "unexpected-host", s.ID, "", "runs on %s, which is neither its home, a fallback nor a live host", self)
				}
			case RoleStandby:
				if len(runningOf(s)) > 0 {
					add(Warn, "standby-running", s.ID, "", "this standby copy is running (expected stopped unless the service has been promoted here)")
				}
			}
			if len(ms.Fallbacks) > 0 {
				for _, c := range live {
					if c.Restart == "always" {
						add(Warn, "restart-always", s.ID, c.Name, "restart policy is always on a service with fallbacks: a stopped standby copy starts again when Docker restarts (use unless-stopped)")
					}
				}
			}
			if ms.VersionLock != nil && len(live) > 0 {
				ok := false
				for _, c := range live {
					if lockHolds(c, ms.VersionLock.Image) {
						ok = true
					}
				}
				if !ok {
					add(Warn, "image-lock", s.ID, "", "image is %s, but the manifest pins %s so a standby matches the owner", live[0].OwnImage(), ms.VersionLock.Image)
				}
			}
		}

		for _, c := range runningOf(s) {
			if c.Health == "unhealthy" {
				add(Error, "unhealthy", s.ID, c.Name, "container reports unhealthy")
			}
			if c.DockerSocket {
				add(Info, "docker-socket", s.ID, c.Name, "the host's Docker socket is mounted (root-equivalent on this host)")
			}
			if c.Privileged {
				add(Info, "privileged", s.ID, c.Name, "runs privileged")
			}
			for _, p := range c.Ports {
				if !p.Public || allowedPublic(ms, p.HostPort) {
					continue
				}
				sev := Warn
				if !s.Compose {
					sev = Info
				}
				add(sev, "public-bind", s.ID, c.Name, "publishes %d/%s on every interface (not listed in public_ports)", p.HostPort, p.Proto)
			}
		}
	}

	if m != nil && self != "" {
		for id, ms := range m.Services {
			role := RoleOn(ms, self)
			if role != RoleOwner && role != RoleLive {
				continue
			}
			var s *Service
			for i := range snap.Services {
				if snap.Services[i].ID == id {
					s = &snap.Services[i]
				}
			}
			if s == nil || len(runningOf(*s)) == 0 {
				add(Error, "not-running", id, "", "%s is the %s of this service but it is not running here", self, role)
			}
		}
	}

	if d, ok := nonlocalBindDrift(snap); ok {
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if r := rank(out[i].Severity) - rank(out[j].Severity); r != 0 {
			return r < 0
		}
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Code < out[j].Code
	})
	return out
}

func rank(s Severity) int {
	switch s {
	case Error:
		return 0
	case Warn:
		return 1
	}
	return 2
}

func allowedPublic(ms *manifest.Service, port int) bool {
	return ms != nil && slices.Contains(ms.PublicPorts, port)
}

// liveContainers drops ephemeral containers.
func liveContainers(s Service) []Container {
	var out []Container
	for _, c := range s.Containers {
		if !c.Ephemeral {
			out = append(out, c)
		}
	}
	return out
}

func runningOf(s Service) []Container {
	var out []Container
	for _, c := range liveContainers(s) {
		if c.Running() {
			out = append(out, c)
		}
	}
	return out
}

// nonlocalBindDrift reports, once per host, a container bound to a specific non-loopback address (a tailnet address) when the kernel
// would refuse that bind before the address exists, as it does at boot ahead of Tailscale.
func nonlocalBindDrift(snap *Snapshot) (Drift, bool) {
	if snap.Host.NonlocalBind == nil || *snap.Host.NonlocalBind {
		return Drift{}, false
	}
	for _, s := range snap.Services {
		for _, c := range runningOf(s) {
			for _, p := range c.Ports {
				if a, err := netip.ParseAddr(p.HostIP); err == nil && !p.Public && !a.IsLoopback() {
					return Drift{Severity: Warn, Code: "nonlocal-bind-off", Service: s.ID, Container: c.Name,
						Message: fmt.Sprintf("binds %s but net.ipv4.ip_nonlocal_bind is 0: it can fail to start at boot before Tailscale is up", p.HostIP)}, true
				}
			}
		}
	}
	return Drift{}, false
}

// lockHolds says whether a container runs what a version_lock pins: the same reference, or, for a lock on a digest (repository@sha256:...), an
// image that was pulled as that digest (the container names its tag; hermes update services converges on the digest).
func lockHolds(c Container, lock string) bool {
	if c.OwnImage() == lock { // the container's own image, also for a parked standby (the pinned one is the compose file's: hermes #350)
		return true
	}
	digest := imageref.Digest(lock) // repository@sha256:..., or repository:tag@sha256:...
	if digest == "" {
		return false
	}
	for _, d := range c.ImageDigests {
		if imageref.Digest(d) == digest && imageref.Name(d) == imageref.Name(lock) {
			return true
		}
	}
	return false
}
