// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"sort"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
)

// Health lists the running containers of the manifest's services with their Docker health, for /health: one line each,
// "<service> <container> <health> <hostnames>", health being healthy, unhealthy, starting or none (no healthcheck), hostnames the service's
// edge hostnames joined by commas, or "-". The status page uses the hostnames to find which of its services a container serves.
func Health(snap *catalog.Snapshot) []string {
	if snap == nil {
		return nil
	}
	var out []string
	for _, svc := range snap.Services {
		if !svc.Declared {
			continue
		}
		hosts := "-"
		if len(svc.Hostnames) > 0 {
			hosts = strings.Join(svc.Hostnames, ",")
		}
		for _, c := range svc.Containers {
			if c.State != "running" || c.Ephemeral {
				continue
			}
			h := c.Health
			if h == "" {
				h = "none"
			}
			out = append(out, svc.ID+" "+c.Name+" "+h+" "+hosts)
		}
	}
	sort.Strings(out)
	return out
}
