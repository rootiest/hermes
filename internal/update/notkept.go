// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"path/filepath"
	"slices"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/standby"
)

// hostFolders are the host's own: a container that mounts one (an agent, a socket, the clock) keeps no data of its service in it.
var hostFolders = []string{"/dev", "/proc", "/sys", "/run", "/var/run", "/var/lib/docker", "/etc/localtime", "/etc/timezone"}

// NotKept is the read-write data of a compose service that an update of it keeps no copy of, so that a rollback could not put it back: what its image
// (every compose service of the project that runs ref) mounts writable, but for the folders the archive holds (kept, and the project's databases,
// which are always archived) and those the manifest says are left out on purpose (meant: update.no_archive). A folder under the home directory is
// named relative to it, any other by its path, a Docker volume by its name, and an anonymous volume by where it is mounted. A mount of which the
// archive holds a part counts as kept: the manifest names what in it is the data (its database, or an update.archive).
func NotKept(cfg standby.Compose, compose, ref, home string, kept, meant []string) []string {
	kept = slices.Clone(kept)
	for _, s := range cfg.Services {
		if IsDatabase(s.Image) {
			dirs, _ := DatabaseData(s, home)
			kept = append(kept, dirs...)
		}
	}
	in := func(p, dir string) bool { return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") }
	var out []string
	for name, s := range cfg.Services {
		if (name != compose && (s.Image == "" || standby.Normalize(s.Image) != ref)) || IsDatabase(s.Image) {
			continue
		}
		for _, v := range s.Volumes {
			if v.ReadOnly {
				continue
			}
			var at string
			held := false
			switch v.Type {
			case "bind":
				at = filepath.Clean(v.Source)
				if at == "/" || slices.ContainsFunc(hostFolders, func(h string) bool { return in(at, h) }) {
					continue
				}
				if r, err := filepath.Rel(home, at); err == nil && r != ".." && !strings.HasPrefix(r, "../") {
					at = r
				}
				held = slices.ContainsFunc(kept, func(k string) bool { return in(at, k) || in(k, at) })
			case "volume":
				if at = v.Source; at == "" {
					at = v.Target
				}
			default:
				continue // tmpfs and the like: nothing outlives the container
			}
			if !held && !slices.ContainsFunc(meant, func(m string) bool { return in(at, m) }) && !slices.Contains(out, at) {
				out = append(out, at)
			}
		}
	}
	slices.Sort(out)
	return out
}
