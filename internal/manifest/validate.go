// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/forge"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
)

var (
	nameRE     = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	unitRE     = regexp.MustCompile(`^[A-Za-z0-9@._:-]+$`)
	tagRE      = regexp.MustCompile(`^tag:[a-z][a-z0-9-]*$`)
	advisoryRE = regexp.MustCompile(`^GHSA(-[0-9a-z]{4}){3}$`)
	iconRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	hostnameRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)
	tailnetV4  = netip.MustParsePrefix("100.64.0.0/10")
	tailnetV6  = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

func isTailnetAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return tailnetV4.Contains(ip) || tailnetV6.Contains(ip)
}

func isPublicIPv4(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !tailnetV4.Contains(ip)
}

// Problems is the list of things wrong with a manifest. Each reads "where: what".
type Problems []string

func (p Problems) Error() string {
	return fmt.Sprintf("%d problems:\n  %s", len(p), strings.Join(p, "\n  "))
}

// Validate checks the manifest against the rules in docs/design.md and returns every problem found, or nil.
func (m *Manifest) Validate() error {
	var p Problems
	add := func(where, format string, a ...any) { p = append(p, where+": "+fmt.Sprintf(format, a...)) }

	if m.Version != Version {
		add("version", "must be %d, got %d", Version, m.Version)
	}
	if len(m.Hosts) == 0 {
		add("hosts", "at least one host is required")
	}

	if a := m.Access; a != nil {
		if !tagRE.MatchString(a.Tag) {
			add("access.tag", "must look like tag:name (lowercase letters, digits, -), got %q", a.Tag)
		}
		if !strings.Contains(a.Owner, "@") || strings.ContainsAny(a.Owner, " \t") {
			add("access.owner", "must be the owner's login (an email address), got %q", a.Owner)
		}
		seen := map[string]bool{}
		for _, t := range a.DeviceTags {
			switch {
			case !tagRE.MatchString(t):
				add("access.device_tags", "must look like tag:name (lowercase letters, digits, -), got %q", t)
			case t == a.Tag:
				add("access.device_tags", "%q is the hosts' tag: a node carrying it is a host or nothing", t)
			case seen[t]:
				add("access.device_tags", "%q is listed twice", t)
			}
			seen[t] = true
		}
	}

	for i, p := range m.ToolingImages {
		if err := validateToolingImage(p); err != nil {
			add(fmt.Sprintf("tooling_images[%d]", i), "%q: %v", p, err)
		}
	}

	seenOrder := map[string]bool{}
	for i, n := range m.DeployOrder {
		where := fmt.Sprintf("deploy_order[%d]", i)
		if _, ok := m.Hosts[n]; !ok {
			add(where, "%q is not a host", n)
		} else if seenOrder[n] {
			add(where, "%q is listed twice", n)
		}
		seenOrder[n] = true
	}

	m.validateProviderNotices(add)

	seenTailnet := map[netip.Addr]string{}
	seenPublic := map[netip.Addr]string{}

	witnesses := 0
	for _, name := range sortedKeys(m.Hosts) {
		h := m.Hosts[name]
		where := "hosts." + name
		if !nameRE.MatchString(name) {
			add(where, "name must match %s", nameRE)
		}
		validateComposeExceptions(where, h.ComposeExceptions, add)
		validateSupportDirs(where, h.SupportDirs, add)
		validateSecretReaders(where, h.SecretReaders, add)
		if ip, err := netip.ParseAddr(h.Tailnet); err != nil {
			add(where+".tailnet", "not an IP address: %q", h.Tailnet)
		} else {
			ip = ip.Unmap()
			if !isTailnetAddr(ip) {
				add(where+".tailnet", "must be a tailnet address (100.64.0.0/10 or fd7a:115c:a1e0::/48), got %q", h.Tailnet)
			}
			if other, dup := seenTailnet[ip]; dup {
				add(where+".tailnet", "%s is already %s's tailnet address", h.Tailnet, other)
			} else {
				seenTailnet[ip] = name
			}
		}
		if h.Public != "" {
			if ip, err := netip.ParseAddr(h.Public); err != nil {
				add(where+".public", "not an IP address: %q", h.Public)
			} else {
				ip = ip.Unmap()
				if other, dup := seenPublic[ip]; dup {
					add(where+".public", "%s is already %s's public address", h.Public, other)
				} else {
					seenPublic[ip] = name
				}
			}
		}
		switch h.Role {
		case RoleWitness:
			witnesses++
		case RoleWorker, RoleStandalone:
		default:
			add(where+".role", "must be %s, %s or %s, got %q", RoleWorker, RoleWitness, RoleStandalone, h.Role)
		}
		if h.Edge && h.Role == RoleStandalone {
			add(where+".edge", "a standalone host cannot be an edge")
		}
		if h.HeartbeatPort != 0 && (h.HeartbeatPort < 1 || h.HeartbeatPort > 65535 || h.HeartbeatPort == 8421) {
			add(where+".heartbeat_port", "not a usable port (1 to 65535, and not the API's 8421): %d", h.HeartbeatPort)
		}
		for _, id := range sortedKeys(h.Checks) {
			c := h.Checks[id]
			cw := where + ".checks." + id
			if !nameRE.MatchString(id) {
				add(cw, "id must match %s", nameRE)
			}
			switch c.Kind {
			case CheckZ2M:
				if c.Target == "" || strings.ContainsAny(c.Target, " /:") {
					add(cw+".target", "z2m needs a container name, got %q", c.Target)
				}
			case CheckOTBR:
				if u, err := url.Parse(c.Target); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					add(cw+".target", "otbr needs the border router's http(s) URL, got %q", c.Target)
				}
			case CheckMatter:
				name, port, ok := strings.Cut(c.Target, ":")
				if p, err := strconv.Atoi(port); !ok || name == "" || err != nil || p < 1 || p > 65535 {
					add(cw+".target", "matter needs container:port, got %q", c.Target)
				}
			case CheckMQTT:
				host, port, err := net.SplitHostPort(c.Target)
				if p, perr := strconv.Atoi(port); err != nil || host == "" || perr != nil || p < 1 || p > 65535 {
					add(cw+".target", "mqtt needs host:port, got %q", c.Target)
				}
			case CheckBluetooth, CheckDevices:
				u, err := url.Parse(c.Target)
				switch {
				case h.Platform == PlatformHAOS:
					if c.Target != TargetSupervisor {
						add(cw+".target", "%s on a %s host needs the target %s, got %q", c.Kind, PlatformHAOS, TargetSupervisor, c.Target)
					}
				case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "":
					add(cw+".target", "%s needs Home Assistant's base http(s) URL, without a path or credentials", c.Kind)
				}
			default:
				add(cw+".kind", "must be z2m, otbr, matter, mqtt, bluetooth or devices, got %q", c.Kind)
			}
		}
		for _, jn := range sortedKeys(h.Jobs) {
			validateJob(where+".jobs."+jn, jn, h.Jobs[jn], add)
		}
		if mt := h.Maintenance; mt != nil {
			validateTask(where+".maintenance.selftest", mt.Selftest, add)
			if c := mt.Prune; c != nil {
				validatePrune(where+".maintenance.prune", c, add)
			}
			if c := mt.CIVolumes; c != nil {
				validateCIVolumes(where+".maintenance.ci-volumes", c, add)
			}
			if c := mt.DiskGuard; c != nil {
				m.validateDiskGuard(where+".maintenance.disk-guard", name, c, add)
			}
			validateTask(where+".maintenance.update", mt.Update, add)
			validateTask(where+".maintenance.provider-notices", mt.ProviderNotices, add)
			if c := mt.HARepairs; c != nil {
				validateHARepairs(where+".maintenance.ha-repairs", c, add)
			}
			if c := mt.Digest; c != nil {
				validateTask(where+".maintenance.digest", c, add)
				switch {
				case h.Role != RoleWitness:
					add(where+".maintenance.digest", "runs on the witness only, and %s is a %s", name, h.Role)
				case m.Notifications == nil || len(m.Notifications.Routes["digest"].Notifiers) == 0 || len(m.Notifications.Routes["digest-push"].Notifiers) == 0:
					add(where+".maintenance.digest", "needs the routes digest and digest-push in notifications.routes")
				}
			}
			if c := mt.IconDigest; c != nil {
				validateTask(where+".maintenance.icon-digest", c, add)
				switch {
				case h.Role != RoleWitness:
					add(where+".maintenance.icon-digest", "runs on the witness only, and %s is a %s", name, h.Role)
				case (h.Notify == nil || h.Notify.NtfyEnv == "") && len(m.Notifiers) == 0:
					add(where+".maintenance.icon-digest", "needs this host's notify.ntfy_env (or declared notifiers) to send anything")
				}
			}
		}
		if h.Notify != nil {
			if h.Notify.NtfyEnv == "" && h.Notify.Secrets == "" {
				add(where+".notify.ntfy_env", "must not be empty (or set secrets)")
			}
			if h.Notify.NtfyEnv != "" {
				if err := checkDirPath(h.Notify.NtfyEnv); err != nil {
					add(where+".notify.ntfy_env", "%v", err)
				}
				if h.Role != RoleWitness {
					add(where+".notify.ntfy_env", "is for the witness only (the weekly icon digest), and %s is a %s", name, h.Role)
				}
			}
			if h.Notify.Secrets != "" {
				if err := checkDirPath(h.Notify.Secrets); err != nil {
					add(where+".notify.secrets", "%v", err)
				}
			}
		}
		if h.PromotedMarker != "" {
			if err := checkDirPath(h.PromotedMarker); err != nil {
				add(where+".promoted_marker", "%v", err)
			}
		}
		if h.MaintenancePages != "" {
			if err := checkDirPath(h.MaintenancePages); err != nil {
				add(where+".maintenance_pages", "%v", err)
			}
		}
		for _, u := range h.Units {
			if !unitRE.MatchString(u) {
				add(where+".units", "not a unit name: %q", u)
			}
		}
		if h.RAMMB < 0 {
			add(where+".ram_mb", "must not be negative")
		}
	}
	if len(m.Hosts) > 0 && witnesses != 1 {
		add("hosts", "exactly one host must have role %s, found %d", RoleWitness, witnesses)
	}
	for _, name := range sortedKeys(m.Devices) {
		d := m.Devices[name]
		where := "devices." + name
		if !nameRE.MatchString(name) {
			add(where, "name must match %s", nameRE)
		}
		if _, clash := m.Hosts[name]; clash {
			add(where, "a device cannot share a name with a host")
		}
		if ip, err := netip.ParseAddr(d.Tailnet); err != nil {
			add(where+".tailnet", "not an IP address: %q", d.Tailnet)
		} else {
			ip = ip.Unmap()
			if !isTailnetAddr(ip) {
				add(where+".tailnet", "must be a tailnet address (100.64.0.0/10 or fd7a:115c:a1e0::/48), got %q", d.Tailnet)
			}
			if other, dup := seenTailnet[ip]; dup {
				add(where+".tailnet", "%s is already %s's tailnet address", d.Tailnet, other)
			} else {
				seenTailnet[ip] = name
			}
		}
	}
	m.validateNotify(add)
	m.validateStatusPage(add)
	m.validateRelease(add)
	m.validateNetProbe(add)
	m.validatePlatform(add)
	m.validateHostKeys(add)
	m.validateSignedReads(add)

	seenBackup := map[string]string{}
	for _, name := range sortedKeys(m.Hosts) {
		for i, b := range m.Hosts[name].Backups {
			where := fmt.Sprintf("hosts.%s.backups[%d]", name, i)
			if !nameRE.MatchString(b.ID) {
				add(where+".id", "must match %s: %q", nameRE, b.ID)
			}
			if other, dup := seenBackup[b.ID]; dup {
				add(where+".id", "%q is already published by %s", b.ID, other)
			}
			seenBackup[b.ID] = name
			if err := checkDirPath(b.Report); err != nil {
				add(where+".report", "%v", err)
			}
			if b.Service != "" {
				if _, ok := m.Services[b.Service]; !ok {
					add(where+".service", "unknown service %q", b.Service)
				}
			}
			for j, p := range b.Paths {
				if err := checkDirPath(p); err != nil {
					add(fmt.Sprintf("%s.paths[%d]", where, j), "%v", err)
				}
			}
			if b.Stays && b.Service == "" {
				add(where, "stays needs the service the backup is of")
			}
			seenDump := map[string]bool{}
			for j, d := range b.Dumps {
				if d == "" || d == "." || d == ".." || strings.ContainsAny(d, "/ \t\n") {
					add(fmt.Sprintf("%s.dumps[%d]", where, j), "must be a file name under the job's stage/dumps, got %q", d)
				}
				if seenDump[d] {
					add(fmt.Sprintf("%s.dumps[%d]", where, j), "%q is listed twice", d)
				}
				seenDump[d] = true
			}
			if job := m.Hosts[name].BackupJob; job != nil {
				m.validateJobBackup(where, b, job, add)
			}
		}
		if job := m.Hosts[name].BackupJob; job != nil {
			validateBackupJob("hosts."+name+".backup_job", job, add)
		}
		if r := m.Hosts[name].BackupReports; r != "" {
			if err := checkDirPath(r); err != nil {
				add("hosts."+name+".backup_reports", "%v", err)
			}
		}
	}

	seenHostnames := map[string]string{}
	byPull := map[string][]string{} // installed_stamp (one old pull) -> the services it fills
	for _, id := range sortedKeys(m.Services) {
		s := m.Services[id]
		where := "services." + id
		if !nameRE.MatchString(id) {
			add(where, "id must match %s", nameRE)
		}
		validateComposeExceptions(where, s.ComposeExceptions, add)
		if err := checkDirPath(s.Compose); err != nil {
			add(where+".compose", "%v", err)
		}
		for host, dir := range s.ComposeOn {
			if _, ok := m.Hosts[host]; !ok {
				add(where+".compose_on", "unknown host %q", host)
			}
			if err := checkDirPath(dir); err != nil {
				add(where+".compose_on."+host, "%v", err)
			}
		}
		m.validatePlacement(where, s, add)
		if s.RunnerDB != "" {
			if err := checkDirPath(s.RunnerDB); err != nil {
				add(where+".runner_db", "%v", err)
			}
		}
		if s.Watch != "" && s.Watch != "ignore" {
			add(where+".watch", "must be ignore or empty, got %q", s.Watch)
		}
		for host, names := range s.StandbyContainers {
			if _, ok := m.Hosts[host]; !ok {
				add(where+".standby_containers", "unknown host %q", host)
			}
			for _, n := range names {
				if n == "" || strings.ContainsAny(n, " /") {
					add(where+".standby_containers."+host, "not a container name: %q", n)
				}
			}
		}
		if s.Budget.RAMMB < 0 || s.Budget.DiskGB < 0 {
			add(where+".budget", "must not be negative")
		}
		if s.Logo != "" && s.Logo != NoLogo && !iconRE.MatchString(s.Logo) {
			add(where+".logo", "must be an icon file name without .svg (lowercase letters, digits, -), or %q: %q", NoLogo, s.Logo)
		}
		for role, icon := range s.Icons {
			if !nameRE.MatchString(role) {
				add(where+".icons", "role must match %s: %q", nameRE, role)
			}
			if !iconRE.MatchString(icon) {
				add(where+".icons."+role, "must be an icon file name without .svg: %q", icon)
			}
		}
		m.validateIconTargets(where, s, add)
		if !slices.Contains([]string{"", "low", "medium", "high"}, s.Criticality) {
			add(where+".criticality", "must be low, medium or high, got %q", s.Criticality)
		}
		for _, port := range s.PublicPorts {
			if port < 1 || port > 65535 {
				add(where+".public_ports", "not a port: %d", port)
			}
		}
		validateHealth(where+".health", s.Health, add)
		for i, d := range s.Data {
			validateData(fmt.Sprintf("%s.data[%d]", where, i), d, add)
		}
		m.validateReplica(where, s, add)
		switch {
		case s.StandbyCopy == "":
		case s.StandbyCopy != NoStandbyCopy:
			add(where+".standby_copy", "must be %q or left out, got %q", NoStandbyCopy, s.StandbyCopy)
		case s.Replica != nil && s.Replica.Install:
			add(where+".standby_copy", "is %q, but its replica installs a copy: keep one of them", NoStandbyCopy)
		}
		if s.Replica != nil && s.Replica.InstalledStamp != "" {
			byPull[s.Replica.InstalledStamp] = append(byPull[s.Replica.InstalledStamp], id)
		}
		if s.Edge != nil {
			if len(s.Edge.Hostnames) == 0 {
				add(where+".edge.hostnames", "at least one hostname is required")
			}
			for _, hn := range s.Edge.Hostnames {
				if !hostnameRE.MatchString(hn) {
					add(where+".edge.hostnames", "not a lowercase DNS name: %q", hn)
				}
				if other, dup := seenHostnames[hn]; dup {
					add(where+".edge.hostnames", "%q is already served by %s", hn, other)
				}
				seenHostnames[hn] = id
			}
			if s.Edge.Flip != nil {
				for _, n := range []string{s.Edge.Flip.Caddy, s.Edge.Flip.Shim} {
					if n != "" && !nameRE.MatchString(n) {
						add(where+".edge.flip", "name must match %s: %q", nameRE, n)
					}
				}
			}
		}
		if s.VersionLock != nil && s.VersionLock.Image == "" {
			add(where+".version_lock.image", "must not be empty")
		}
		if s.Changelog != "" {
			if u, err := url.Parse(strings.ReplaceAll(s.Changelog, "{version}", "1.0.0")); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				add(where+".changelog", "must be an http(s) URL ({version} is replaced with the version), got %q", s.Changelog)
			}
		}
		for _, c := range sortedKeys(s.Upstream) {
			if _, ok := forge.ParseRepo(s.Upstream[c]); !ok {
				add(where+".upstream", "must be a repository on github.com, gitea.com or codeberg.org (github.com/owner/name), got %q", s.Upstream[c])
			}
		}
		for _, id := range sortedKeys(s.AcceptedAdvisories) {
			if !advisoryRE.MatchString(id) {
				add(where+".accepted_advisories", "must be a GitHub advisory's ID (GHSA-xxxx-xxxx-xxxx), got %q", id)
			} else if strings.TrimSpace(s.AcceptedAdvisories[id]) == "" {
				add(where+".accepted_advisories."+id, "must say why it is accepted")
			}
		}
		for _, r := range s.Update.Ranges() {
			w := where + ".update"
			if r.Compose != "" {
				w += "." + r.Compose
			}
			switch r.Range {
			case UpdateNone:
			case UpdatePatch, UpdateMinor:
				if s.VersionLock != nil {
					add(w, "%s would move the version that version_lock pins: keep one of them (update: none is allowed with a lock)", r.Range)
				}
			default:
				add(w, "must be patch, minor or none, got %q", r.Range)
			}
		}
		validateUpdateArchive(where+".update."+UpdateArchiveKey, s, add)
		for i, p := range s.Update.NoArchive {
			if p == "" || p == "." || p == "/" || path.Clean(p) != p || strings.HasPrefix(p, "../") {
				add(fmt.Sprintf("%s.update.%s[%d]", where, UpdateNoArchiveKey, i), "must be a clean path (under the home directory, or absolute) or a Docker volume's name, got %q", p)
			}
		}
	}
	// one copier per old pull: the services it fills are installed by Hermes all together, or none
	for _, stamp := range sortedKeys(byPull) {
		ids := byPull[stamp]
		var on, off []string
		for _, id := range ids {
			if m.Services[id].Replica.Install {
				on = append(on, id)
			} else {
				off = append(off, id)
			}
		}
		if len(on) > 0 && len(off) > 0 {
			add("services."+on[0]+".replica.install", "the old pull that writes %s also fills %v: they switch together, or the pull and Hermes would both fill one standby", stamp, off)
		}
	}
	m.validateFailover(add)
	m.validateDNS(add)
	if len(p) == 0 {
		return nil
	}
	sort.Strings(p)
	return p
}

// validatePlacement checks home/fallbacks/live: a service has either a home (with ordered fallbacks) or runs live on several hosts.
func (m *Manifest) validatePlacement(where string, s Service, add func(string, string, ...any)) {
	known := func(w, host string) (Host, bool) {
		h, ok := m.Hosts[host]
		if !ok {
			add(w, "unknown host %q", host)
		}
		return h, ok
	}
	switch {
	case s.Home != "" && len(s.Live) > 0:
		add(where, "set either home or live, not both")
	case s.Home == "" && len(s.Live) == 0:
		add(where, "set home (single owner) or live (several hosts)")
	}
	if s.Home != "" {
		h, ok := known(where+".home", s.Home)
		if ok && h.Role == RoleStandalone && len(s.Fallbacks) > 0 {
			add(where+".fallbacks", "a service on a standalone host cannot have fallbacks")
		}
	}
	seen := map[string]bool{}
	for _, f := range s.Fallbacks {
		if f == s.Home {
			add(where+".fallbacks", "%q is the home host", f)
		}
		if seen[f] {
			add(where+".fallbacks", "%q is listed twice", f)
		}
		seen[f] = true
		if h, ok := known(where+".fallbacks", f); ok && h.Role == RoleStandalone {
			add(where+".fallbacks", "%q is standalone and cannot take over services", f)
		}
	}
	seen = map[string]bool{}
	for _, l := range s.Live {
		if seen[l] {
			add(where+".live", "%q is listed twice", l)
		}
		seen[l] = true
		known(where+".live", l)
	}
	if len(s.Live) > 0 && len(s.Fallbacks) > 0 {
		add(where+".fallbacks", "a live service runs on all its hosts and has no fallbacks")
	}
}

// validateToolingImage checks a never-remove entry: a repository or repository:tag, with path.Match wildcards, that is not nothing but wildcards.
func validateToolingImage(p string) error {
	if p == "" || strings.ContainsAny(p, " @") {
		return fmt.Errorf("must be a repository or repository:tag, without spaces or @")
	}
	if _, err := path.Match(p, "x"); err != nil {
		return err
	}
	if strings.Trim(p, "*?/:") == "" {
		return fmt.Errorf("matches everything; name the images to protect")
	}
	return nil
}

// validateAge checks an optional duration setting (empty is allowed: the default or "off" applies).
func validateAge(where string, s string, add func(string, string, ...any)) {
	if s == "" {
		return
	}
	if d, err := time.ParseDuration(s); err != nil || d < time.Hour || d > 365*24*time.Hour {
		add(where, "must be a duration between 1h and 8760h (a week is 168h), got %q", s)
	}
}

// validateCIImagePattern is stricter than a glob needs to be: the pattern selects images to remove, so it must name a registry and owner literally
// (git.rootiest.dev/rootiest/*-ci). A bare * or *-ci cannot be written by mistake.
func validateCIImagePattern(p string) error {
	if _, err := path.Match(p, "x"); err != nil {
		return err
	}
	if strings.ContainsAny(p, " :@") {
		return fmt.Errorf("it matches a repository, not a tag or digest (no spaces, colons or @)")
	}
	parts := strings.SplitN(p, "/", 3)
	if len(parts) < 3 || strings.ContainsAny(parts[0]+parts[1], "*?[\\") || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return fmt.Errorf("it must start with a literal registry and owner, such as git.rootiest.dev/rootiest/*-ci")
	}
	return nil
}

func validatePrune(where string, c *PruneConfig, add func(string, string, ...any)) {
	validateTask(where, &c.TaskConfig, add)
	for i, p := range c.CIImageTags {
		if err := validateCIImagePattern(p); err != nil {
			add(fmt.Sprintf("%s.ci_image_tags[%d]", where, i), "%q: %v", p, err)
		}
	}
	validateAge(where+".build_cache_older_than", c.BuildCacheOlderThan, add)
	validateAge(where+".superseded_older_than", c.SupersededOlderThan, add)
	validateAge(where+".orphaned_older_than", c.OrphanedOlderThan, add)
	if c.SupersededKeep != nil && (*c.SupersededKeep < 0 || *c.SupersededKeep > 10) {
		add(where+".superseded_keep", "must be between 0 and 10, got %d", *c.SupersededKeep)
	}
	if c.SupersededKeep != nil && c.SupersededOlderThan == "" {
		add(where+".superseded_keep", "has no effect without superseded_older_than")
	}
}

// validateJob checks a watched cron job.
func validateJob(where, name string, j Job, add func(string, string, ...any)) {
	if !nameRE.MatchString(name) {
		add(where, "name must match %s", nameRE)
	}
	switch {
	case j.Schedule != "" || j.Grace != "":
		if j.MaxAge != "" {
			add(where+".max_age", "cannot be used with schedule and grace: a scheduled job is stale its grace after it is due")
		}
		if j.Schedule == "" {
			add(where+".schedule", "is required with grace: when the job is due (for example \"sun 03:00\")")
		} else if _, err := schedule.Parse(j.Schedule); err != nil {
			add(where+".schedule", "%v", err)
		}
		if j.Grace == "" {
			add(where+".grace", "is required with schedule: how long the job may stay due before it is stale (for example 48h)")
		} else if d, err := time.ParseDuration(j.Grace); err != nil || d < time.Minute || d > 30*24*time.Hour {
			add(where+".grace", "must be a duration between 1m and 720h, got %q", j.Grace)
		}
	case j.MaxAge == "":
		add(where+".max_age", "is required (or schedule and grace): how long the job may go without succeeding (for example 15m or 7h)")
	default:
		if d, err := time.ParseDuration(j.MaxAge); err != nil || d < time.Minute || d > 365*24*time.Hour {
			add(where+".max_age", "must be a duration between 1m and 8760h, got %q", j.MaxAge)
		}
	}
	if j.Artifact != "" {
		if err := checkDirPath(j.Artifact); err != nil {
			add(where+".artifact", "%v", err)
		}
	}
}

func (m *Manifest) validateDiskGuard(where, host string, c *DiskGuardConfig, add func(string, string, ...any)) {
	validateTask(where, &c.TaskConfig, add)
	var low, resume int64
	var err error
	if c.Low == "" {
		add(where+".low", "is required (for example 6GiB)")
	} else if low, err = ParseSize(c.Low); err != nil {
		add(where+".low", "%v", err)
	} else if low < 100<<20 {
		add(where+".low", "%s is too small to protect anything (at least 100MiB)", c.Low)
	}
	if c.Resume != "" {
		if resume, err = ParseSize(c.Resume); err != nil {
			add(where+".resume", "%v", err)
		} else if low > 0 && resume <= low {
			add(where+".resume", "must be more than low (%s), or the guard would flap", c.Low)
		}
	}
	if c.Path != "" && (!path.IsAbs(c.Path) || path.Clean(c.Path) != c.Path) {
		add(where+".path", "must be a clean absolute path (the filesystem to measure), got %q", c.Path)
	}
	seen := map[string]bool{}
	for i, id := range c.Stop {
		w := fmt.Sprintf("%s.stop[%d]", where, i)
		s, ok := m.Services[id]
		switch {
		case !ok:
			add(w, "%q is not a service in this manifest", id)
		case seen[id]:
			add(w, "%q is listed twice", id)
		case !serviceOnHost(s, host):
			add(w, "service %q does not run on host %s", id, host)
		}
		seen[id] = true
	}
	if len(c.Stop) == 0 && c.AutoResume {
		add(where+".auto_resume", "has nothing to resume: stop is empty")
	}
}

// haRepairsIgnoreRE is what ha-repairs may ignore: Supervisor's "unsupported system" notices, which it raises again after every restart on a host
// it does not support (a Supervised install on Debian 13). Nothing broader: no wildcards, no other domain.
var haRepairsIgnoreRE = regexp.MustCompile(`^hassio/unsupported_system_[a-z0-9_]+$`)

func validateHARepairs(where string, c *HARepairsConfig, add func(string, string, ...any)) {
	validateTask(where, &c.TaskConfig, add)
	if c.URL != "" {
		u, err := url.Parse(c.URL)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "":
			add(where+".url", "must be Home Assistant's http(s) URL, got %q", c.URL)
		case u.User != nil:
			add(where+".url", "must not carry credentials (the token is read from token_file)")
		case (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "":
			add(where+".url", "must be the base URL only, without a path, got %q", c.URL)
		}
	}
	if c.TokenFile != "" {
		if err := checkDirPath(c.TokenFile); err != nil {
			add(where+".token_file", "%v", err)
		} else if c.TokenFile == ".." || strings.HasPrefix(c.TokenFile, "../") || strings.Contains(c.TokenFile, "/../") || strings.HasSuffix(c.TokenFile, "/..") {
			add(where+".token_file", "must not contain .., got %q", c.TokenFile)
		}
	}
	if len(c.Ignore) == 0 {
		add(where+".ignore", "is required: the Repairs issues to ignore, as domain/issue_id (for example hassio/unsupported_system_os)")
	}
	seen := map[string]bool{}
	for i, id := range c.Ignore {
		w := fmt.Sprintf("%s.ignore[%d]", where, i)
		switch {
		case !haRepairsIgnoreRE.MatchString(id):
			add(w, "must be hassio/unsupported_system_<name> (no wildcards, nothing else), got %q", id)
		case seen[id]:
			add(w, "%q is listed twice", id)
		}
		seen[id] = true
	}
}

var (
	iconSourceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*\.(svg|png|webp|ico|jpg|jpeg)$`)
	// themeSourceRE: a service theme's files under icons/themes/ (the generated stylesheets, an app's theme JSON, the fonts they load,
	// a script served beside a stylesheet).
	themeSourceRE = regexp.MustCompile(`^themes/[A-Za-z0-9][A-Za-z0-9._/-]*\.(css|json|js|woff2|woff)$`)
	containerRE   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

// IsTheme says whether a target is a file of a service theme (under icons/themes/) rather than an icon.
func (t IconTarget) IsTheme() bool {
	return strings.HasPrefix(t.Source, "themes/")
}

// HasIconTargets says whether a service lists any target that is an icon, not a theme file: what icons_untracked and
// icon-untracked are about.
func (s Service) HasIconTargets() bool {
	for _, t := range s.IconTargets {
		if !t.IsTheme() {
			return true
		}
	}
	return false
}

// IconHost is the host that carries a target's deployment: the one it names, else the service's home (else its first live host).
func (s Service) IconHost(t IconTarget) string {
	switch {
	case t.Host != "":
		return t.Host
	case s.Home != "":
		return s.Home
	case len(s.Live) > 0:
		return s.Live[0]
	}
	return ""
}

func (m *Manifest) validateIconTargets(where string, s Service, add func(string, string, ...any)) {
	if s.HasIconTargets() && s.IconsUntracked != "" {
		add(where+".icons_untracked", "contradicts icon_targets: a service either lists its icon targets or says why it has none (theme targets do not count)")
	}
	seen := map[string]bool{}
	for i, t := range s.IconTargets {
		w := fmt.Sprintf("%s.icon_targets[%d]", where, i)
		if !(iconSourceRE.MatchString(t.Source) || themeSourceRE.MatchString(t.Source)) || checkRelPath(t.Source) != nil {
			add(w+".source", "must be a clean path under icons/ of rootiest-icons with an image extension (svg, png, webp, ico, jpg), or a theme file under themes/ (css, json, js, woff2, woff), got %q", t.Source)
		}
		host := s.IconHost(t)
		switch {
		case host == "":
			add(w+".host", "is required: the service has no home or live host to default to")
		case m.Hosts[host].Tailnet == "":
			add(w+".host", "unknown host %q", host)
		case !serviceOnHost(s, host):
			add(w+".host", "%s does not carry this service", host)
		}
		v := t.Verify
		switch {
		case t.Record && v != nil:
			add(w, "is either verify or record, not both")
		case !t.Record && v == nil:
			add(w, "needs verify (file, container or url) or record: true")
		case v != nil:
			m.validateIconVerify(w+".verify", *v, add)
		}
		key := host + "\x00" + t.Source + "\x00"
		if v != nil {
			key += v.File + "\x00" + v.Container + "\x00" + v.Path + "\x00" + v.URL
		}
		if seen[key] {
			add(w, "duplicates an earlier target")
		}
		seen[key] = true
	}
}

func (m *Manifest) validateIconVerify(w string, v IconVerify, add func(string, string, ...any)) {
	n := 0
	for _, set := range []bool{v.File != "", v.Container != "", v.URL != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		add(w, "must say exactly one of file, container (with path) or url")
		return
	}
	switch {
	case v.File != "":
		if v.Path != "" {
			add(w+".path", "belongs with container")
		}
		if err := checkDirPath(v.File); err != nil {
			add(w+".file", "%v", err)
		}
	case v.Container != "":
		if !containerRE.MatchString(v.Container) {
			add(w+".container", "not a container name: %q", v.Container)
		}
		if !path.IsAbs(v.Path) || path.Clean(v.Path) != v.Path || v.Path == "/" {
			add(w+".path", "must be a clean absolute path inside the container, got %q", v.Path)
		}
	default:
		if v.Path != "" {
			add(w+".path", "belongs with container")
		}
		u, err := url.Parse(v.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
			add(w+".url", "must be an http or https URL without credentials, got %q", v.URL)
		}
	}
}

// serviceOnHost reports whether a service is declared to run, or to stand by, on a host.
func serviceOnHost(s Service, host string) bool {
	if s.Home == host {
		return true
	}
	for _, l := range [][]string{s.Fallbacks, s.Live} {
		for _, h := range l {
			if h == host {
				return true
			}
		}
	}
	_, ok := s.ComposeOn[host]
	return ok
}

func validateCIVolumes(where string, c *CIVolumesConfig, add func(string, string, ...any)) {
	validateTask(where, &c.TaskConfig, add)
	validateAge(where+".volumes_older_than", c.VolumesOlderThan, add)
	validateAge(where+".containers_older_than", c.ContainersOlderThan, add)
	validateAge(where+".anonymous_volumes_older_than", c.AnonymousVolumesOlderThan, add)
	validateAge(where+".networks_older_than", c.NetworksOlderThan, add)
}

// validateTask checks the settings every maintenance task takes.
func validateTask(where string, c *TaskConfig, add func(string, string, ...any)) {
	if c == nil {
		return
	}
	switch c.Mode {
	case "", ModeOff, ModeDryRun, ModeOn:
	default:
		add(where+".mode", "must be %s, %s or %s, got %q", ModeOff, ModeDryRun, ModeOn, c.Mode)
	}
	if c.Schedule == "" {
		add(where+".schedule", "is required (every 1h, daily 04:13 or sun 04:13, UTC)")
	} else if _, err := schedule.Parse(c.Schedule); err != nil {
		add(where+".schedule", "%v", err)
	}
	if c.Timeout != "" {
		if d, err := time.ParseDuration(c.Timeout); err != nil || d < time.Second || d > 24*time.Hour {
			add(where+".timeout", "must be a duration between 1s and 24h, got %q", c.Timeout)
		}
	}
	if c.MaxObjects < 0 {
		add(where+".max_objects", "must be positive, got %d", c.MaxObjects)
	}
	if c.MaxGB < 0 {
		add(where+".max_gb", "must be positive, got %d", c.MaxGB)
	}
}

func validateHealth(where string, h Health, add func(string, string, ...any)) {
	if h.HTTP != "" && h.TCP != "" {
		add(where, "set http or tcp, not both")
	}
	if h.HTTP != "" {
		u, err := url.Parse(strings.ReplaceAll(h.HTTP, "{host}", "example"))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add(where+".http", "not an http(s) URL: %q", h.HTTP)
		}
	}
	if h.TCP != "" {
		hp := strings.ReplaceAll(h.TCP, "{host}", "example")
		if _, err := netip.ParseAddrPort(strings.Replace(hp, "example", "192.0.2.1", 1)); err != nil {
			add(where+".tcp", "not host:port: %q", h.TCP)
		}
	}
}

var (
	volumeRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	tableRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func validateData(where string, d Data, add func(string, string, ...any)) {
	switch d.Kind {
	case KindSQLite, KindBoltDB, KindPostgres, KindCouchDB, KindFiles:
		switch {
		case d.Volume != "" && (d.Kind == KindPostgres || d.Kind == KindCouchDB):
			add(where+".volume", "is for sqlite, boltdb and files, not %s", d.Kind)
		case d.Volume != "" && d.Kind == KindFiles && d.Path == "":
			// the whole volume
		default:
			if err := checkRelPath(d.Path); err != nil {
				add(where+".path", "%v", err)
			}
		}
	case KindNone:
		if d.Path != "" {
			add(where+".path", "must be empty for kind none")
		}
		if d.Volume != "" {
			add(where+".volume", "must be empty for kind none")
		}
	default:
		add(where+".kind", "must be sqlite, boltdb, postgres, couchdb, files or none, got %q", d.Kind)
	}
	if d.Volume != "" && !volumeRE.MatchString(d.Volume) {
		add(where+".volume", "not a Docker volume name: %q", d.Volume)
	}
	if d.Container != "" {
		switch {
		case d.Volume == "" && d.Mount == "":
			add(where+".container", "belongs with volume or mount: it names the container that has the data mounted")
		case !containerRE.MatchString(d.Container):
			add(where+".container", "not a container name: %q", d.Container)
		}
	}
	if d.Mount != "" {
		switch {
		case d.Container == "":
			add(where+".mount", "needs container: Hermes reads the folder through that container")
		case d.Volume != "":
			add(where+".mount", "is for a folder under the home directory; a volume's place in the container is found from its name")
		case d.Kind != KindFiles:
			add(where+".mount", "only valid for kind files")
		case d.Path == "":
			add(where+".path", "is required with mount: the folder under the home directory that is mounted")
		case !path.IsAbs(d.Mount) || path.Clean(d.Mount) != d.Mount || d.Mount == "/":
			add(where+".mount", "must be a clean absolute path inside the container, got %q", d.Mount)
		}
	}
	if d.Pause && (d.Container == "" || d.Kind != KindFiles) {
		add(where+".pause", "needs container and kind files: it holds that container paused while its data is copied")
	}
	if len(d.Exclude) > 0 && d.Kind != KindFiles {
		add(where+".exclude", "only valid for kind files")
	}
	if d.IgnoreMode && d.Kind != KindFiles {
		add(where+".ignore_mode", "only valid for kind files")
	}
	if len(d.Volatile) > 0 && d.Kind != KindSQLite {
		add(where+".volatile", "only valid for kind sqlite")
	}
	for _, t := range d.Volatile {
		if !tableRE.MatchString(t) {
			add(where+".volatile", "not a table name: %q", t)
		}
	}
	if len(d.InstallIgnore) > 0 && d.Kind != KindSQLite {
		add(where+".install_ignore", "only valid for kind sqlite")
	}
	for _, n := range d.InstallIgnore {
		table, column, dotted := strings.Cut(n, ".")
		if !tableRE.MatchString(table) || dotted && !tableRE.MatchString(column) {
			add(where+".install_ignore", "not a table or table.column: %q", n)
		}
	}
	if d.Standby != "" {
		if d.Kind == KindNone || d.Kind == KindPostgres || d.Kind == KindCouchDB {
			add(where+".standby", "is for sqlite, boltdb and files, not %s", d.Kind)
		} else if err := checkRelPath(d.Standby); err != nil {
			add(where+".standby", "%v", err)
		}
	}
	if d.Interval != "" {
		if iv, err := time.ParseDuration(d.Interval); err != nil || iv < time.Minute {
			add(where+".interval", "must be a duration of at least 1m, got %q", d.Interval)
		}
	}
}

// ReplicaHosts is where a service's live data is and where it is copied to: the replica block's From and To, else the service's home and fallbacks.
func (s Service) ReplicaHosts() (from string, to []string) {
	if s.Replica == nil {
		return "", nil
	}
	from, to = s.Replica.From, s.Replica.To
	if from == "" {
		from = s.Home
	}
	if len(to) == 0 {
		to = s.Fallbacks
	}
	return from, to
}

func (m *Manifest) validateReplica(where string, s Service, add func(string, string, ...any)) {
	r := s.Replica
	if r == nil {
		return
	}
	w := where + ".replica"
	validateTask(w, &r.TaskConfig, add)
	from, to := s.ReplicaHosts()
	switch {
	case from == "":
		add(w+".from", "is required: the service has no home (it runs on several hosts), so say which host holds the live data")
	case m.Hosts[from].Tailnet == "":
		add(w+".from", "unknown host %q", from)
	case !serviceOnHost(s, from):
		add(w+".from", "%s does not carry this service", from)
	}
	if len(to) == 0 {
		add(w+".to", "is required: the service has no fallbacks to copy to")
	}
	seen := map[string]bool{}
	for _, h := range to {
		switch {
		case m.Hosts[h].Tailnet == "":
			add(w+".to", "unknown host %q", h)
		case h == from:
			add(w+".to", "%s is where the data is", h)
		case seen[h]:
			add(w+".to", "lists %s twice", h)
		case !serviceOnHost(s, h):
			add(w+".to", "%s does not carry this service", h)
		}
		seen[h] = true
	}
	if r.Stamp != "" {
		if err := checkRelPath(r.Stamp); err != nil {
			add(w+".stamp", "%v", err)
		}
	}
	if r.InstalledStamp != "" {
		if err := checkRelPath(r.InstalledStamp); err != nil {
			add(w+".installed_stamp", "%v", err)
		}
		if r.Stamp == "" && !r.Install {
			add(w+".installed_stamp", "needs stamp: there is nothing to compare the installed stamp with")
		}
	}
	if r.Install {
		if r.Mode != ModeOn {
			add(w+".install", "needs mode: on (dry-run and off copy nothing)")
		}
		if r.Stamp != "" {
			add(w+".stamp", "goes with install: the old snapshot job is retired, and Hermes snapshots on its schedule")
		}
		for i, d := range s.Data {
			if d.Kind == KindBoltDB && !coveredByTree(s.Data, d) {
				add(fmt.Sprintf("%s.data[%d]", where, i), "is a BoltDB file: it is installed as part of a files tree that holds it and does not exclude it (docs/rollout/replication.md)")
			} else if d.Kind != KindSQLite && d.Kind != KindFiles && d.Kind != KindBoltDB && d.Kind != KindNone {
				add(fmt.Sprintf("%s.data[%d]", where, i), "is %s: only SQLite databases, file trees and BoltDB inside one are installed so far", d.Kind)
			}
			if d.Volume != "" && d.Kind != KindNone {
				add(fmt.Sprintf("%s.data[%d]", where, i), "is in a volume (%s): installing into a volume comes later (docs/rollout/replication.md)", d.Volume)
			}
		}
	}
	real := 0
	for i, d := range s.Data {
		if d.Volume != "" && d.Container == "" {
			add(fmt.Sprintf("%s.data[%d].container", where, i), "is required to replicate a volume: the running container that has %s mounted, which Hermes reads it through", d.Volume)
		}
		if d.Volume != "" && d.Standby == "" && d.Kind != KindNone {
			add(fmt.Sprintf("%s.data[%d].standby", where, i), "is required to replicate a volume: where the old pull keeps its copy on the fallback (a volume has no path under the home directory to default to)")
		}
		switch d.Kind {
		case KindSQLite, KindBoltDB, KindFiles:
			real++
		case KindNone:
		default:
			add(fmt.Sprintf("%s.data[%d].kind", where, i), "%s cannot be replicated in M3 (docs/rollout/replication.md)", d.Kind)
		}
	}
	if real == 0 {
		add(w, "has no data to replicate: list sqlite, boltdb or files data on the service")
	}
}

// validateUpdateArchive checks a service's update.archive (hermes #349): each path is a clean path under the home directory inside one of the
// service's data entries (what it limits is the archive of its data), and every database entry of its data (sqlite, boltdb) is in one of them:
// the database is what a new version migrates, and a rollback onto the new schema would not start.
func validateUpdateArchive(where string, s Service, add func(string, string, ...any)) {
	a := s.Update.Archive
	if a == nil {
		return
	}
	if len(a) == 0 {
		add(where, "must name at least one path (leave it out and the update archives the service's data entries)")
		return
	}
	in := func(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }
	for i, p := range a {
		w := fmt.Sprintf("%s[%d]", where, i)
		if err := checkRelPath(p); err != nil {
			add(w, "%v", err)
			continue
		}
		ok := false
		for _, d := range s.Data {
			if d.Path != "" && d.Volume == "" && in(p, d.Path) {
				ok = true
			}
		}
		if !ok {
			add(w, "%s is in none of the service's data entries (under the home directory, not in a volume)", p)
		}
	}
	for i, d := range s.Data {
		if (d.Kind != KindSQLite && d.Kind != KindBoltDB) || d.Path == "" || d.Volume != "" {
			continue
		}
		covered := false
		for _, p := range a {
			if in(d.Path, p) {
				covered = true
			}
		}
		if !covered {
			add(where, "leaves out the database %s (data[%d]): a rollback could not put back the schema a new version migrated", d.Path, i)
		}
	}
}

// coveredByTree says whether a data entry's file lies in another entry's files tree, which does not exclude it: the tree carries the file.
func coveredByTree(all []Data, d Data) bool {
	for _, t := range all {
		if t.Kind != KindFiles || t.Path == "" || t.Volume != "" {
			continue
		}
		rel, ok := strings.CutPrefix(d.Path, t.Path+"/")
		if !ok {
			continue
		}
		excluded := false
		for _, pat := range t.Exclude {
			if pat == rel || pat == path.Base(rel) || pat == d.Path {
				excluded = true
			}
		}
		if !excluded {
			return true
		}
	}
	return false
}

// checkDirPath accepts a Compose directory: a clean absolute path (a stack kept outside the home directory, for example one managed by
// Portainer) or a clean relative path under the home directory.
func checkDirPath(p string) error {
	if path.IsAbs(p) {
		if path.Clean(p) != p || p == "/" {
			return fmt.Errorf("must be a clean path, got %q", p)
		}
		return nil
	}
	return checkRelPath(p)
}

// checkRelPath accepts a clean relative path that stays under the host's home.
func checkRelPath(p string) error {
	switch {
	case p == "":
		return fmt.Errorf("must not be empty")
	case path.IsAbs(p):
		return fmt.Errorf("must be relative to the host's home, got %q", p)
	case path.Clean(p) != p || p == "." || p == ".." || strings.HasPrefix(p, "../"):
		return fmt.Errorf("must be a clean path inside the home directory, got %q", p)
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// validateBackupJob checks a host's backup_job: at least one path, each clean and listed once, mounted at its own path; excludes one line each.
func validateBackupJob(where string, job *BackupJob, add func(string, string, ...any)) {
	if len(job.Paths) == 0 {
		add(where+".paths", "must list at least one directory")
	}
	seen := map[string]bool{}
	for i, p := range job.Paths {
		if err := checkDirPath(p.Path); err != nil {
			add(fmt.Sprintf("%s.paths[%d]", where, i), "%v", err)
		} else if strings.ContainsAny(p.Path, " \t\n:") {
			add(fmt.Sprintf("%s.paths[%d]", where, i), "must have no spaces or colons (it is mounted as path:path), got %q", p.Path)
		}
		if seen[p.Path] {
			add(fmt.Sprintf("%s.paths[%d]", where, i), "%q is listed twice", p.Path)
		}
		seen[p.Path] = true
	}
	for i, e := range job.Excludes {
		if strings.TrimSpace(e) == "" || strings.ContainsAny(e, "\n\r") {
			add(fmt.Sprintf("%s.excludes[%d]", where, i), "must be one non-empty pattern, got %q", e)
		}
	}
}

// validateJobBackup checks a backup on a host whose job the manifest describes: its paths are required (the job reports and checks them),
// overlap the job's paths, and, for a backup that moves with its group, are where its data is on every host of the group.
func (m *Manifest) validateJobBackup(where string, b Backup, job *BackupJob, add func(string, string, ...any)) {
	if len(b.Paths) == 0 {
		add(where+".paths", "required on a host with backup_job: where the backup's data is")
	}
	// a backup path lies under a job path, or holds some (Hestia's home is /var/lib/homeassistant, the job backs up five folders of it)
	overlaps := func(p string) bool {
		for _, jp := range job.Paths {
			if p == jp.Path || strings.HasPrefix(p, jp.Path+"/") || strings.HasPrefix(jp.Path, p+"/") {
				return true
			}
		}
		return false
	}
	for j, p := range b.Paths {
		if !overlaps(p) {
			add(fmt.Sprintf("%s.paths[%d]", where, j), "%q neither lies under nor holds any of the job's paths (written the same way: relative or absolute)", p)
		}
	}
	svc, ok := m.Services[b.Service]
	if b.Stays || !ok {
		return
	}
	g, ok := m.FailoverGroups[svc.Failover]
	if !ok || g.Drill {
		return
	}
	for _, h := range append([]string{g.Home}, g.Backups...) {
		if d, ok := svc.ComposeOn[h]; ok && d != svc.Compose {
			add(where+".paths", "the backup moves with group %s and its paths are used on every host of it, but %s keeps %s in %s on %s", svc.Failover, b.Service, b.Service, d, h)
		}
	}
}
