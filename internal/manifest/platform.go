// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import "slices"

// Platforms a host's Hermes can run on. Unset is the usual one: a systemd user service with Docker beside it.
const (
	// PlatformHAOS is a Home Assistant OS host, where Hermes runs as an add-on (docs/haos.md): no Docker access, no systemd, no API. It serves the
	// heartbeat pages, its vitals and checks, sends notifications and runs the connectivity probe; nothing else.
	PlatformHAOS = "haos"
)

// HAOS says whether the host runs Hermes as a Home Assistant OS add-on.
func (h Host) HAOS() bool { return h.Platform == PlatformHAOS }

// ServesAPI says whether the host's Hermes serves the API on port 8421, so that other hosts may ask it for its view, a relay, a reach check or its
// history. A Home Assistant OS host does not: the add-on cannot reach tailscaled to tell who is calling.
func (h Host) ServesAPI() bool { return !h.HAOS() }

// validatePlatform checks the platform field, and that a Home Assistant OS host is given only what such a host can do.
func (m *Manifest) validatePlatform(add func(path, format string, args ...any)) {
	for _, name := range sortedKeys(m.Hosts) {
		h := m.Hosts[name]
		where := "hosts." + name
		switch h.Platform {
		case "", PlatformHAOS:
		default:
			add(where+".platform", "must be %s or unset, got %q", PlatformHAOS, h.Platform)
			continue
		}
		if !h.HAOS() {
			continue
		}
		if h.Role != RoleStandalone {
			add(where+".role", "a %s host must be %s", PlatformHAOS, RoleStandalone)
		}
		refuse := func(field string, set bool) {
			if set {
				add(where+"."+field, "not on a %s host (no Docker, systemd or cron there)", PlatformHAOS)
			}
		}
		refuse("require_signed_reads", h.RequireSignedReads)
		refuse("units", len(h.Units) > 0)
		refuse("backups", len(h.Backups) > 0)
		refuse("backup_job", h.BackupJob != nil)
		refuse("backup_reports", h.BackupReports != "")
		refuse("maintenance", h.Maintenance != nil)
		refuse("jobs", len(h.Jobs) > 0)
		refuse("promoted_marker", h.PromotedMarker != "")
		refuse("maintenance_pages", h.MaintenancePages != "")
		refuse("support_dirs", len(h.SupportDirs) > 0)
		refuse("secret_readers", len(h.SecretReaders) > 0)
		refuse("compose_exceptions", len(h.ComposeExceptions) > 0)
		for _, id := range sortedKeys(h.Checks) {
			if k := h.Checks[id].Kind; k == CheckZ2M { // matter is checked through the server's API there (docs/haos.md)
				add(where+".checks."+id+".kind", "%s needs Docker, which a %s host does not give Hermes", k, PlatformHAOS)
			}
		}
		for _, sn := range sortedKeys(m.Services) {
			s := m.Services[sn]
			if s.Home == name || slices.Contains(s.Fallbacks, name) || slices.Contains(s.Live, name) {
				add("services."+sn, "cannot run on %s, a %s host", name, PlatformHAOS)
			}
		}
		for _, gn := range sortedKeys(m.FailoverGroups) {
			g := m.FailoverGroups[gn]
			if g.Home == name || slices.Contains(g.Backups, name) || g.Decider == name {
				add("failover_groups."+gn, "cannot include %s, a %s host", name, PlatformHAOS)
			}
		}
		if m.StatusPage != nil && slices.Contains(m.StatusPage.Hosts, name) {
			add("status_page.hosts", "cannot include %s, a %s host", name, PlatformHAOS)
		}
		if m.DNS != nil {
			for i, t := range m.DNS.Targets {
				if slices.Contains(t.Hosts, name) || t.Decider == name {
					add("dns.targets", "target %d cannot use %s, a %s host", i, name, PlatformHAOS)
				}
			}
		}
	}
}
