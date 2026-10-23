// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package probe produces the pages the status page reads from each host's heartbeat (docs/m1.md): /problems, /vitals and the
// internet check behind /, in the formats the bash heartbeat used, from the catalog's snapshot.
package probe

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Rules are what Problems needs besides the snapshot.
type Rules struct {
	Self     string
	Manifest *manifest.Manifest // may be nil
	Promoted bool               // this host's promoted marker exists: its standby copies are serving
	// GroupPromoted says whether a failover group is promoted on this host (this host is its first backup and the group's marker exists). When it is set, a
	// service that belongs to a group is judged by its own group's marker and not by Promoted: one group's promotion must not make the stopped standby copies of
	// every other group on the host (or of a drill group, whose marker is its own) look like failures. A service in no group still follows Promoted.
	GroupPromoted func(group string) bool
}

// GroupPromotedFunc is Rules.GroupPromoted for host self: a group is promoted here when self is its first backup and its marker file exists (a relative path is
// under home).
func GroupPromotedFunc(m *manifest.Manifest, self, home string) func(string) bool {
	return func(group string) bool {
		g, ok := m.FailoverGroups[group]
		if !ok || len(g.Backups) == 0 || g.Backups[0] != self {
			return false
		}
		marker := m.GroupMarker(group)
		if marker == "" {
			return false
		}
		if !filepath.IsAbs(marker) {
			marker = filepath.Join(home, marker)
		}
		_, err := os.Stat(marker)
		return err == nil
	}
}

// Problems returns the lines of /problems: every container or unit that should be running and is not. It reproduces report.sh:
//
//   - a container is considered only if its restart policy is always or unless-stopped, or its label rootiest.heartbeat is watch;
//     never if the label is ignore or the service is marked watch: ignore;
//   - standby copies (a standby service here, or a container named in the service's standby_containers for this host) are skipped
//     unless the host is promoted (for a service in a failover group: unless that group is, see Rules.GroupPromoted); containers of a service that is
//     paused_when_promoted are skipped while it is;
//   - not running: "exited (code N)" or the state; running and unhealthy; running with no network (and not sharing another container's).
//
// The lines are sorted, so two runs compare equal.
func Problems(snap *catalog.Snapshot, r Rules) []string {
	var out []string
	for _, svc := range snap.Services {
		var ms *manifest.Service
		promoted := r.Promoted
		if r.Manifest != nil && svc.Declared {
			v := r.Manifest.Services[svc.ID]
			ms = &v
			if g := r.Manifest.Membership(svc.ID).Group; g != "" && r.GroupPromoted != nil {
				promoted = r.GroupPromoted(g)
			}
		}
		for _, c := range svc.Containers {
			if c.Heartbeat == "ignore" || (ms != nil && ms.Watch == "ignore") {
				continue
			}
			if c.Restart != "always" && c.Restart != "unless-stopped" && c.Heartbeat != "watch" {
				continue
			}
			standby := svc.Role == catalog.RoleStandby
			if ms != nil {
				for _, n := range ms.StandbyContainers[r.Self] {
					if n == c.Name {
						standby = true
					}
				}
			}
			if standby && !promoted {
				continue
			}
			if ms != nil && ms.PausedWhenPromoted && promoted {
				continue
			}
			switch {
			case c.State == "exited":
				out = append(out, fmt.Sprintf("container %s exited (code %d)", c.Name, c.ExitCode))
			case c.State != "running":
				out = append(out, fmt.Sprintf("container %s %s", c.Name, c.State))
			case c.Health == "unhealthy":
				out = append(out, fmt.Sprintf("container %s unhealthy", c.Name))
			case len(c.Networks) == 0 && !strings.HasPrefix(c.NetworkMode, "container:"):
				out = append(out, fmt.Sprintf("container %s no network", c.Name))
			}
		}
	}
	for _, u := range snap.Units {
		if u.State != "active" {
			out = append(out, fmt.Sprintf("unit %s %s", u.Name, u.State))
		}
	}
	for _, r := range snap.Runners {
		out = append(out, fmt.Sprintf("runner %s offline in Gitea since %s UTC", r.Name, r.LastOnline))
	}
	sort.Strings(out)
	return out
}
