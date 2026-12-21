// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package catalog observes what actually runs on this host (Docker plus host facts), merges it with the manifest's intent,
// and reports the difference as drift. It never records environment values, labels or file contents.
package catalog

import "time"

// Snapshot is one observation of this host.
type Snapshot struct {
	TakenAt  time.Time `json:"taken_at"`
	Host     HostFacts `json:"host"`
	Services []Service `json:"services"`
	Units    []Unit    `json:"units,omitempty"`           // systemd units the manifest says must be active, with their state
	Runners  []Runner  `json:"runners_offline,omitempty"` // CI runners Gitea has not heard from (only on the host that runs Gitea)
}

// Unit is the state of one systemd unit, as `systemctl is-active` reports it.
type Unit struct {
	Name  string `json:"name"`
	State string `json:"state"` // active, inactive, failed, ... or unknown
}

// HostFacts describes the machine.
type HostFacts struct {
	Name          string     `json:"name,omitempty"` // manifest name, if this host was identified
	Hostname      string     `json:"hostname"`
	Kernel        string     `json:"kernel,omitempty"`
	CPUs          int        `json:"cpus"`
	MemTotalMB    int        `json:"mem_total_mb"`
	MemAvailMB    int        `json:"mem_available_mb"`
	SwapTotalMB   int        `json:"swap_total_mb"`
	SwapUsedMB    int        `json:"swap_used_mb"`
	DiskTotalGB   float64    `json:"disk_total_gb"`
	DiskFreeGB    float64    `json:"disk_free_gb"`
	Load          [3]float64 `json:"load"`
	UptimeSeconds int64      `json:"uptime_seconds"`
	DockerVersion string     `json:"docker_version,omitempty"`
	NonlocalBind  *bool      `json:"ip_nonlocal_bind,omitempty"` // lets a container bind a tailnet address before Tailscale is up
	Hermes        string     `json:"hermes_version"`
	// ManifestSigned is when the manifest this host runs was signed (its .sig), which orders deploys: a host whose peers run a manifest signed later
	// was left behind by one. Absent when it is not signed.
	ManifestSigned *time.Time `json:"manifest_signed,omitempty"`
	// ManifestSHA256 is the hash of the manifest file this host runs, so a reader can tell whether its own copy is the one deployed (hermes docs,
	// docs/rollout/generated-docs.md).
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
}

// Service is a Compose project (or a lone container), with the manifest's view of it when there is one.
type Service struct {
	ID          string            `json:"id"`
	Declared    bool              `json:"declared"`       // present in the manifest
	Compose     bool              `json:"compose"`        // a Compose project; false for a container started by hand or by a supervisor
	Role        string            `json:"role,omitempty"` // owner, standby, live or unexpected (declared services only)
	Name        string            `json:"name,omitempty"` // display name from the manifest
	Group       string            `json:"group,omitempty"`
	Dir         string            `json:"dir,omitempty"` // Compose working directory
	Criticality string            `json:"criticality,omitempty"`
	Hostnames   []string          `json:"hostnames,omitempty"`
	Logo        string            `json:"logo,omitempty"`  // declared icon (a rootiest-icons file name), "none" if it has none
	Icons       map[string]string `json:"icons,omitempty"` // further declared icons by role
	Containers  []Container       `json:"containers"`
}

// Container is the observed state of one container.
type Container struct {
	Name string `json:"name"`
	// Image is the image reference the container runs, or, for a stopped container of a standby, the one its compose file pins (hermes #350): a
	// promotion's compose up recreates it from the file, so the parked container's own image says nothing about what would run.
	Image string `json:"image"`
	// ContainerImage is the parked container's own image reference, set only when it differs from Image (an image_id and image_digests are
	// always of the container's own image).
	ContainerImage string     `json:"container_image,omitempty"`
	ImageID        string     `json:"image_id"`
	ImageDigests   []string   `json:"image_digests,omitempty"` // the repository@sha256 references its image was pulled as (none: built or loaded here)
	State          string     `json:"state"`                   // running, exited, ...
	Health         string     `json:"health,omitempty"`        // healthy, unhealthy, starting
	Restart        string     `json:"restart"`                 // restart policy
	StartedAt      *time.Time `json:"started_at,omitempty"`
	MemBytes       uint64     `json:"mem_bytes,omitempty"`
	MemLimit       uint64     `json:"mem_limit,omitempty"` // 0 = none
	Ports          []Port     `json:"ports,omitempty"`
	Networks       []string   `json:"networks,omitempty"`
	Privileged     bool       `json:"privileged,omitempty"`
	DockerSocket   bool       `json:"docker_socket,omitempty"` // the host's Docker socket is mounted into it
	Ephemeral      bool       `json:"ephemeral,omitempty"`     // a CI job container or a one-off job
	ExitCode       int        `json:"exit_code,omitempty"`     // of the last run, when it is not running
	NetworkMode    string     `json:"network_mode,omitempty"`  // default, host, none, container:<name>, or a network name
	Heartbeat      string     `json:"heartbeat,omitempty"`     // the rootiest.heartbeat label: "watch" or "ignore" (the only label besides Compose's that is read)
}

// Port is a published port.
type Port struct {
	HostIP        string `json:"host_ip"`
	HostPort      int    `json:"host_port"`
	ContainerPort int    `json:"container_port"`
	Proto         string `json:"proto"`
	Public        bool   `json:"public"` // bound to every interface
}

// Running reports whether the container is running.
func (c Container) Running() bool { return c.State == "running" }

// OwnImage is the image reference the container itself was created from: ContainerImage when Image is a standby's pinned image, else Image.
func (c Container) OwnImage() string {
	if c.ContainerImage != "" {
		return c.ContainerImage
	}
	return c.Image
}
