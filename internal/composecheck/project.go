// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	yaml "go.yaml.in/yaml/v3"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// project is one folder being checked.
type project struct {
	dir, name string
	host      manifest.Host
	public    []int                                           // host ports its manifest services may publish on every interface
	addAt     func(level, rule, svc, format string, a ...any) // level "" is the rule's own
	tracked   map[string]bool                                 // files git tracks from upstream (F5): exempt from the file rules
}

// backupRE matches copies kept beside the files: x.bak, x.bak-2026, x.old, x.orig, x.pre-<change>, x.backup, x.prev, x.save, x~. The pre- and
// backup forms need a name before them, so a dotfile like .pre-commit-config.yaml is not one.
var backupRE = regexp.MustCompile(`\.bak|\.old$|\.orig$|.\.pre-|.\.backup|\.prev$|\.save$|~$`)

func (p *project) add(rule, svc, format string, a ...any) { p.addAt("", rule, svc, format, a...) }

func (p *project) check() {
	p.tracked = p.gitTracked()
	p.checkFiles()
	main := filepath.Join(p.dir, "compose.yaml")
	raw, err := os.ReadFile(main)
	if err != nil {
		if !p.tracked["compose.yaml"] {
			p.add("F1", "", "no compose.yaml")
		}
		return
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		p.add("F1", "", "compose.yaml is not a YAML mapping")
		return
	}
	top := doc.Content[0]
	if len(top.Content) < 2 || top.Content[0].Value != "name" || top.Content[1].Value != p.name {
		p.add("F2", "", "the first key is not name: %s", p.name)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "#") {
		p.add("F3", "", "compose.yaml has no header comment")
	}
	files := []string{}
	for _, inc := range includes(top) {
		files = append(files, filepath.Join(p.dir, inc))
	}
	files = append(files, main, filepath.Join(p.dir, "compose.override.yaml"))
	// mounts holds each service's volumes: merged across the files as Compose merges them, by container path, so an override that points
	// a path at a folder replaces the named volume upstream's file mounts there.
	services, mounts := map[string]map[string]any{}, map[string][]any{}
	for _, f := range files {
		var m map[string]any
		b, err := os.ReadFile(f)
		if err != nil || yaml.Unmarshal(b, &m) != nil {
			continue
		}
		replace := volumesReplaced(b)
		if _, ok := m["version"]; ok && !p.tracked[rel(p.dir, f)] {
			p.add("F4", "", "%s has a version: key", rel(p.dir, f))
		}
		for n, s := range asMap(m["services"]) {
			sm := asMap(s)
			if services[n] == nil {
				services[n] = map[string]any{}
			}
			for k, v := range sm {
				services[n][k] = v // an override replaces a key whole; close enough for these rules (volumes are merged below)
			}
			if v, ok := sm["volumes"]; ok {
				mounts[n] = mergeMounts(mounts[n], list(v), replace[n])
			}
		}
	}
	// D3 is about what a service mounts: a top-level declaration no service uses (upstream's, left in its own file) holds no data.
	volumes := map[string]bool{}
	for n, l := range mounts {
		services[n]["volumes"] = l
		for _, v := range l {
			if isNamedVolume(v) {
				volumes[volumeSource(v)] = true
			}
		}
	}
	for _, n := range sortedKeys(services) {
		p.checkService(n, services[n])
	}
	for _, n := range sortedKeys(volumes) {
		p.add("D3", "", "named volume %s (only throwaway caches may be named volumes)", n)
	}
	p.checkUpstream()
}

// checkFiles applies the rules about the files in the folder: C5, F1, K2.
func (p *project) checkFiles() {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return
	}
	var backups []string
	for _, e := range entries {
		n := e.Name()
		if p.tracked[n] || e.IsDir() {
			continue
		}
		switch {
		case backupRE.MatchString(n):
			backups = append(backups, n)
			if isEnvFile(n) {
				p.checkMode(n) // a copy of .env holds the same secrets
			}
		case slices.Contains(composeNames, n) && n != "compose.yaml" && n != "compose.override.yaml":
			p.add("F1", "", "%s (the project file is compose.yaml, host changes go in compose.override.yaml)", n)
		case isEnvFile(n):
			if n != ".env" && n != ".env.example" {
				p.add("K2", "", "%s (secrets go in .env; .env.example is the only other env file)", n)
			}
			p.checkMode(n)
		}
	}
	if len(backups) > 0 {
		p.add("C5", "", "%d backup copies beside the files (they belong in .bak/): %s", len(backups), short(backups))
	}
	if bak, err := os.ReadDir(filepath.Join(p.dir, ".bak")); err == nil {
		for _, e := range bak {
			if !e.IsDir() && isEnvFile(e.Name()) {
				p.checkMode(filepath.Join(".bak", e.Name()))
			}
		}
	}
}

func isEnvFile(n string) bool {
	return strings.HasPrefix(n, ".env") || strings.HasSuffix(n, ".env") || strings.Contains(n, ".env.")
}

func (p *project) checkMode(n string) {
	if strings.HasSuffix(n, ".env.example") || strings.HasSuffix(n, ".example.env") {
		return
	}
	path := filepath.Join(p.dir, n)
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm()&0o077 == 0 {
		return
	}
	perm := st.Mode().Perm()
	if perm&0o007 == 0 {
		// Group bits alone may be an ACL's mask: private if only the host's secret_readers get in.
		var owner uint32
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			owner = sys.Uid
		}
		ok, who := aclPrivate(path, owner, p.host.SecretReaders)
		if ok {
			return
		}
		if who != "" {
			p.add("K2", "", "%s is readable through its ACL by %s (want 0600, or only the host's secret_readers)", n, who)
			return
		}
	}
	p.add("K2", "", "%s is mode %04o (want 0600)", n, perm)
}

// gitTracked lists the files git tracks in the folder, when the folder is a checkout of upstream (F5).
func (p *project) gitTracked() map[string]bool {
	out := map[string]bool{}
	if _, err := os.Stat(filepath.Join(p.dir, ".git")); err != nil {
		return out
	}
	b, err := exec.Command("git", "-C", p.dir, "ls-files").Output()
	if err != nil {
		return out
	}
	for _, f := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		out[f] = true
	}
	return out
}

// checkUpstream reports tracked upstream files that were changed in place (F5).
func (p *project) checkUpstream() {
	if len(p.tracked) == 0 {
		return
	}
	b, err := exec.Command("git", "-C", p.dir, "status", "--porcelain", "--untracked-files=no").Output()
	if err != nil {
		return
	}
	var changed []string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if len(l) > 3 {
			changed = append(changed, l[3:])
		}
	}
	if len(changed) > 0 {
		p.add("F5", "", "upstream files changed in place: %s", short(changed))
	}
}

// includes are the files compose.yaml pulls in with include: (short or long syntax).
func includes(top *yaml.Node) []string {
	var out []string
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value != "include" {
			continue
		}
		for _, it := range top.Content[i+1].Content {
			if it.Kind == yaml.ScalarNode {
				out = append(out, it.Value)
				continue
			}
			for j := 0; j+1 < len(it.Content); j += 2 {
				if it.Content[j].Value != "path" {
					continue
				}
				v := it.Content[j+1]
				if v.Kind == yaml.ScalarNode {
					out = append(out, v.Value)
				}
				for _, s := range v.Content {
					out = append(out, s.Value)
				}
			}
		}
	}
	return out
}

func rel(dir, f string) string {
	if r, err := filepath.Rel(dir, f); err == nil {
		return r
	}
	return f
}

// volumesReplaced reads which services of a Compose file tag their volumes: with !override or !reset, which replace the list the earlier
// files built instead of merging into it.
func volumesReplaced(b []byte) map[string]bool {
	var doc struct {
		Services map[string]struct {
			Volumes yaml.Node `yaml:"volumes"`
		} `yaml:"services"`
	}
	out := map[string]bool{}
	if yaml.Unmarshal(b, &doc) != nil {
		return out
	}
	for n, s := range doc.Services {
		out[n] = s.Volumes.Tag == "!override" || s.Volumes.Tag == "!reset"
	}
	return out
}

// mergeMounts adds a file's volumes for a service to those of the files before it, as Compose does: an entry replaces the one mounted at the
// same container path, others are added; replace starts over.
func mergeMounts(old, add []any, replace bool) []any {
	if replace {
		old = nil
	}
	out := slices.Clone(old)
	for _, v := range add {
		t := volumeTarget(v)
		i := slices.IndexFunc(out, func(o any) bool { return t != "" && volumeTarget(o) == t })
		if i >= 0 {
			out[i] = v
		} else {
			out = append(out, v)
		}
	}
	return out
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
