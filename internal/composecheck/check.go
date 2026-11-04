// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package composecheck checks the Compose projects of a host against the compose standard (rootiest-infra docs/compose-standard.md). It reads file
// names, modes and Compose files only: never an environment file, and never a value it finds (a finding names keys, not what they hold).
package composecheck

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Finding is one way a project, or the host, breaks a rule.
type Finding struct {
	Rule    string `json:"rule"`
	Level   string `json:"level"`             // error or warn (manifest.ComposeRules)
	Project string `json:"project"`           // the folder under ~/docker; "host" for host-wide rules
	Service string `json:"service,omitempty"` // the Compose service, when the finding is about one
	Detail  string `json:"detail"`
}

// Options say what to check.
type Options struct {
	Home     string             // the home directory: projects live in Home/docker
	Host     string             // this host's name in the manifest
	Manifest *manifest.Manifest // required
	// Dirs are the project folders to check. Empty means every entry of Home/docker, plus the host-wide rules (C1, C3, H1).
	Dirs []string
	// DaemonJSON is Docker's daemon configuration, for H1; empty skips H1.
	DaemonJSON string
}

// HostProject is the Project of findings about the host rather than a folder.
const HostProject = "host"

var kebabRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// Check runs every rule over the projects and returns what breaks them, minus what the manifest excuses, errors first.
func Check(o Options) ([]Finding, error) {
	if o.Manifest == nil {
		return nil, fmt.Errorf("a manifest is required")
	}
	host, ok := o.Manifest.Hosts[o.Host]
	if !ok {
		return nil, fmt.Errorf("host %q is not in the manifest", o.Host)
	}
	root := filepath.Join(o.Home, "docker")
	var out []Finding
	addAt := func(ex []manifest.ComposeException, level, rule, project, svc, format string, a ...any) {
		if manifest.Excuses(host.ComposeExceptions, rule, svc) || manifest.Excuses(ex, rule, svc) {
			return
		}
		out = append(out, Finding{Rule: rule, Level: cmp.Or(level, manifest.ComposeRules[rule]), Project: project, Service: svc, Detail: fmt.Sprintf(format, a...)})
	}
	add := func(ex []manifest.ComposeException, rule, project, svc, format string, a ...any) {
		addAt(ex, "", rule, project, svc, format, a...)
	}

	dirs := o.Dirs
	if len(dirs) == 0 {
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			switch {
			case name == ".retired" || slices.Contains(host.SupportDirs, name):
			case !e.IsDir():
				add(nil, "C3", name, "", "a loose file in ~/docker (move it into a project, or to .retired/)")
			case !hasCompose(filepath.Join(root, name)):
				add(nil, "C3", name, "", "neither a Compose project nor one of this host's support_dirs")
			default:
				dirs = append(dirs, filepath.Join(root, name))
			}
		}
		for _, id := range sortedKeys(o.Manifest.Services) {
			s := o.Manifest.Services[id]
			if d := s.ComposeDir(o.Host); s.OnHost(o.Host) && d != "" && filepath.Dir(d) != "docker" {
				add(s.ComposeExceptions, "C1", d, "", "service %s keeps its Compose project outside ~/docker", id)
			}
		}
		if o.DaemonJSON != "" {
			for _, d := range checkDaemon(o.DaemonJSON) {
				add(nil, "H1", HostProject, d.Part, "%s", d.Detail)
			}
		}
	}

	for _, dir := range dirs {
		dir, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		name := filepath.Base(dir)
		svcs := servicesFor(o.Manifest, o.Host, name)
		var ex []manifest.ComposeException
		var public []int
		for _, s := range svcs {
			ex = append(ex, s.ComposeExceptions...)
			public = append(public, s.PublicPorts...)
		}
		if filepath.Dir(dir) != root {
			add(ex, "C1", name, "", "%s is not a folder of ~/docker", dir)
		}
		if !kebabRE.MatchString(name) {
			add(ex, "C2", name, "", "the folder name is not lowercase kebab-case")
		}
		if len(svcs) == 0 {
			add(ex, "C4", name, "", "no manifest service on %s has compose: docker/%s", o.Host, name)
		}
		p := project{dir: dir, name: name, host: host, public: public, addAt: func(level, rule, svc, format string, a ...any) {
			addAt(ex, level, rule, name, svc, format, a...)
		}}
		p.check()
	}

	slices.SortStableFunc(out, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(levelRank(a.Level), levelRank(b.Level)), cmp.Compare(a.Project, b.Project), cmp.Compare(a.Rule, b.Rule),
			cmp.Compare(a.Service, b.Service))
	})
	return out, nil
}

// servicesFor returns the manifest services whose Compose project on host is ~/docker/<name>.
func servicesFor(m *manifest.Manifest, host, name string) []manifest.Service {
	var out []manifest.Service
	for _, id := range sortedKeys(m.Services) {
		s := m.Services[id]
		if s.OnHost(host) && s.ComposeDir(host) == "docker/"+name {
			out = append(out, s)
		}
	}
	return out
}

// composeNames are every file name Compose picks up by itself, the standard's own two first.
var composeNames = []string{"compose.yaml", "compose.override.yaml", "compose.yml", "compose.override.yml",
	"docker-compose.yaml", "docker-compose.yml", "docker-compose.override.yaml", "docker-compose.override.yml"}

func hasCompose(dir string) bool {
	return slices.ContainsFunc(composeNames, func(n string) bool {
		_, err := os.Stat(filepath.Join(dir, n))
		return err == nil
	})
}

func levelRank(l string) int {
	if l == "error" {
		return 0
	}
	return 1
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func short(names []string) string {
	if len(names) > 5 {
		return strings.Join(names[:5], ", ") + fmt.Sprintf(" and %d more", len(names)-5)
	}
	return strings.Join(names, ", ")
}
