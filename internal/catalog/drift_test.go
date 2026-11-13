// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"testing"
)

func svc(id string, declared, compose bool, role string, cs ...Container) Service {
	return Service{ID: id, Declared: declared, Compose: compose, Role: role, Containers: cs}
}

func run(name, image, restart string, ports ...Port) Container {
	return Container{Name: name, Image: image, State: "running", Restart: restart, Ports: ports}
}

func codes(ds []Drift) map[string]Drift {
	m := map[string]Drift{}
	for _, d := range ds {
		m[d.Code+"/"+d.Service] = d
	}
	return m
}

func TestDrifts(t *testing.T) {
	m := testMan(t)
	pub := Port{HostIP: "", HostPort: 8080, ContainerPort: 80, Proto: "tcp", Public: true}
	caddyPub := Port{HostIP: "0.0.0.0", HostPort: 443, ContainerPort: 443, Proto: "tcp", Public: true}

	tests := []struct {
		name     string
		self     string
		snap     *Snapshot
		want     []string // "code/service" expected
		wantNone []string
	}{
		{"owner running with the pinned image is clean", "gamma",
			&Snapshot{Services: []Service{svc("git", true, true, RoleOwner, run("gitea", "gitea/gitea:28.1.0", "unless-stopped"))}},
			nil, []string{"restart-always/git", "image-lock/git", "not-running/git"}},
		{"owner missing", "gamma", &Snapshot{}, []string{"not-running/git"}, nil},
		{"owner only has an exited container", "gamma",
			&Snapshot{Services: []Service{svc("git", true, true, RoleOwner, Container{Name: "gitea", Image: "gitea/gitea:28.1.0", State: "exited", Restart: "no"})}},
			[]string{"not-running/git"}, nil},
		{"live service missing on a live host", "alpha", &Snapshot{}, []string{"not-running/proxy"}, nil},
		{"standby stopped is fine", "alpha",
			&Snapshot{Services: []Service{svc("git", true, true, RoleStandby, Container{Name: "gitea", Image: "gitea/gitea:28.1.0", State: "exited", Restart: "no"})}},
			nil, []string{"standby-running/git", "not-running/git"}},
		{"standby running", "alpha",
			&Snapshot{Services: []Service{svc("git", true, true, RoleStandby, run("gitea", "gitea/gitea:28.1.0", "unless-stopped"))}},
			[]string{"standby-running/git"}, nil},
		{"unexpected host", "gamma",
			&Snapshot{Services: []Service{svc("proxy", true, true, RoleUnexpected, run("caddy", "caddy", "no"))}},
			[]string{"unexpected-host/proxy"}, nil},
		{"restart always with fallbacks", "gamma",
			&Snapshot{Services: []Service{svc("git", true, true, RoleOwner, run("gitea", "gitea/gitea:28.1.0", "always"))}},
			[]string{"restart-always/git"}, nil},
		{"restart always without fallbacks is fine", "alpha",
			&Snapshot{Services: []Service{svc("proxy", true, true, RoleLive, run("caddy", "caddy", "always"))}},
			nil, []string{"restart-always/proxy"}},
		{"image differs from the pin", "gamma",
			&Snapshot{Services: []Service{svc("git", true, true, RoleOwner, run("gitea", "gitea/gitea:28", "no"))}},
			[]string{"image-lock/git"}, nil},
		{"undeclared compose project", "gamma",
			&Snapshot{Services: []Service{svc("stray", false, true, "", run("stray", "nginx", "no"))}},
			[]string{"undeclared-service/stray"}, nil},
		{"unmanaged lone container is only info", "gamma",
			&Snapshot{Services: []Service{svc("hassio_dns", false, false, "", run("hassio_dns", "x", "no"))}},
			[]string{"unmanaged-container/hassio_dns"}, nil},
		{"public bind not allowed", "gamma",
			&Snapshot{Services: []Service{svc("stray", false, true, "", run("stray", "nginx", "no", pub))}},
			[]string{"public-bind/stray"}, nil},
		{"public bind allowed by the manifest", "alpha",
			&Snapshot{Services: []Service{svc("proxy", true, true, RoleLive, run("caddy", "caddy", "no", caddyPub))}},
			nil, []string{"public-bind/proxy"}},
		{"unhealthy container", "gamma",
			&Snapshot{Services: []Service{svc("git", true, true, RoleOwner, Container{Name: "gitea", Image: "gitea/gitea:28.1.0", State: "running", Health: "unhealthy", Restart: "no"})}},
			[]string{"unhealthy/git"}, nil},
		{"docker socket and privileged are noted", "gamma",
			&Snapshot{Services: []Service{svc("stray", false, true, "", Container{Name: "r", State: "running", Restart: "no", DockerSocket: true, Privileged: true})}},
			[]string{"docker-socket/stray", "privileged/stray"}, nil},
		{"an exited container keeps no unhealthy, public bind or socket findings", "gamma",
			&Snapshot{Services: []Service{svc("stray", false, true, "", Container{Name: "old", State: "exited", Health: "unhealthy", Restart: "no", DockerSocket: true, Ports: []Port{pub}})}},
			nil, []string{"unhealthy/stray", "public-bind/stray", "docker-socket/stray"}},
		{"ephemeral containers are ignored", "gamma",
			&Snapshot{Services: []Service{svc("GITEA-ACTIONS-TASK-1", false, false, "", Container{Name: "GITEA-ACTIONS-TASK-1", State: "running", Ephemeral: true})}},
			nil, []string{"unmanaged-container/GITEA-ACTIONS-TASK-1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := codes(Drifts(tc.snap, m, tc.self))
			for _, w := range tc.want {
				if _, ok := got[w]; !ok {
					t.Errorf("missing %s; got %v", w, keys(got))
				}
			}
			for _, w := range tc.wantNone {
				if _, ok := got[w]; ok {
					t.Errorf("unexpected %s", w)
				}
			}
		})
	}
}

func keys(m map[string]Drift) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

func TestNonlocalBind(t *testing.T) {
	off, on := false, true
	tail := Container{Name: "mm", State: "running", Ports: []Port{{HostIP: "100.64.0.3", HostPort: 8065, Proto: "tcp"}}}
	mk := func(nb *bool) *Snapshot {
		return &Snapshot{Host: HostFacts{NonlocalBind: nb}, Services: []Service{svc("mm", false, true, "", tail)}}
	}
	if _, ok := codes(Drifts(mk(&off), nil, ""))["nonlocal-bind-off/mm"]; !ok {
		t.Error("a tailnet bind with ip_nonlocal_bind=0 must be reported")
	}
	if _, ok := codes(Drifts(mk(&on), nil, ""))["nonlocal-bind-off/mm"]; ok {
		t.Error("no finding when ip_nonlocal_bind=1")
	}
	if _, ok := codes(Drifts(mk(nil), nil, ""))["nonlocal-bind-off/mm"]; ok {
		t.Error("no finding when the setting is unknown")
	}
}

func TestDriftsAreOrderedBySeverity(t *testing.T) {
	m := testMan(t)
	snap := &Snapshot{Services: []Service{
		svc("hassio_dns", false, false, "", run("hassio_dns", "x", "no")),
		svc("stray", false, true, "", run("stray", "nginx", "no")),
	}}
	ds := Drifts(snap, m, "gamma")
	for i := 1; i < len(ds); i++ {
		if rank(ds[i-1].Severity) > rank(ds[i].Severity) {
			t.Fatalf("not ordered by severity: %+v", ds)
		}
	}
	if ds[0].Severity != Error {
		t.Errorf("the missing owner (an error) must come first: %+v", ds[0])
	}
}

func TestNonlocalBindIgnoresStoppedContainers(t *testing.T) {
	off := false
	stopped := Container{Name: "old", State: "exited", Ports: []Port{{HostIP: "100.64.0.3", HostPort: 9000, Proto: "tcp"}}}
	snap := &Snapshot{Host: HostFacts{NonlocalBind: &off}, Services: []Service{svc("old", false, true, "", stopped)}}
	if _, ok := codes(Drifts(snap, nil, ""))["nonlocal-bind-off/old"]; ok {
		t.Error("a stopped container does not bind anything now")
	}
}

// A version_lock on a digest holds for a container that runs its tag but was pulled as that digest (hermes update services converges on it).
func TestALockOnADigestHoldsForTheImagePulledAsIt(t *testing.T) {
	c := Container{Image: "gitea/gitea:28", ImageDigests: []string{"gitea/gitea@sha256:abc"}}
	for lock, want := range map[string]bool{
		"gitea/gitea:28":                      true,
		"gitea/gitea@sha256:abc":              true,
		"docker.io/gitea/gitea@sha256:abc":    true,
		"gitea/gitea@sha256:other":            false,
		"other/gitea@sha256:abc":              false,
		"gitea/gitea:29":                      false,
		"gitea/gitea:28@sha256:abc":           true, // a lock that names the tag and the digest (hermes #256)
		"docker.io/gitea/gitea:28@sha256:abc": true,
		"gitea/gitea:28@sha256:other":         false,
	} {
		if got := lockHolds(c, lock); got != want {
			t.Errorf("%s: %v, want %v", lock, got, want)
		}
	}
}
