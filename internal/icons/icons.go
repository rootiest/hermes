// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package icons relates the manifest's icon declarations to the rootiest-icons repository, the source of truth for every icon.
package icons

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Use is one place the manifest says an icon is used.
type Use struct {
	Service string `json:"service"`
	Role    string `json:"role"` // "logo", or the key under icons
	Name    string `json:"name"` // the icon's file name without .svg
}

// Uses lists every icon the manifest declares (a logo of "none" is not an icon), sorted by service, then role.
func Uses(m *manifest.Manifest) []Use {
	var out []Use
	for id, s := range m.Services {
		if s.Logo != "" && s.Logo != manifest.NoLogo {
			out = append(out, Use{id, "logo", s.Logo})
		}
		for role, name := range s.Icons {
			out = append(out, Use{id, role, name})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Role < out[j].Role
	})
	return out
}

// Result is what a check of the manifest against an icons checkout found.
type Result struct {
	Missing []Use    `json:"missing"` // declared but not in the repository
	Unused  []string `json:"unused"`  // in the repository but no service declares them (informational: icons can be used by hand elsewhere)
	// MissingSources are icon targets whose source file is not in the repository: the file was renamed or removed upstream, or the manifest has a typo.
	MissingSources []TargetRef `json:"missing_sources"`
}

// TargetRef names one icon target of a service.
type TargetRef struct {
	Service string `json:"service"`
	Source  string `json:"source"`
}

// Targets lists every icon target the manifest declares, sorted by service, then source, then host.
func Targets(m *manifest.Manifest) []TargetRef {
	var out []TargetRef
	for id, s := range m.Services {
		for _, t := range s.IconTargets {
			out = append(out, TargetRef{id, t.Source})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Source < out[j].Source
	})
	return out
}

// Check compares the manifest with a checkout of rootiest-icons at dir. An icon exists when icons/color/<name>.svg does.
func Check(m *manifest.Manifest, dir string) (*Result, error) {
	colorDir := filepath.Join(dir, "icons", "color")
	entries, err := os.ReadDir(colorDir)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".svg"); ok && !e.IsDir() {
			have[n] = true
		}
	}
	res := &Result{Missing: []Use{}, Unused: []string{}, MissingSources: []TargetRef{}}
	iconsDir := filepath.Join(dir, "icons")
	seen := map[TargetRef]bool{}
	for _, t := range Targets(m) {
		if seen[t] {
			continue
		}
		seen[t] = true
		// the manifest validated the path as clean and relative, so it cannot leave icons/
		if st, err := os.Stat(filepath.Join(iconsDir, filepath.FromSlash(t.Source))); err != nil || !st.Mode().IsRegular() {
			res.MissingSources = append(res.MissingSources, t)
		}
	}
	used := map[string]bool{}
	for _, u := range Uses(m) {
		used[u.Name] = true
		if !have[u.Name] {
			res.Missing = append(res.Missing, u)
		}
	}
	for n := range have {
		if !used[n] {
			res.Unused = append(res.Unused, n)
		}
	}
	sort.Strings(res.Unused)
	return res, nil
}
