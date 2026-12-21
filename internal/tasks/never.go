// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	yaml "go.yaml.in/yaml/v3"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// SplitRef splits an image reference "registry/owner/name:tag" into the repository and the tag ("" when there is none). A colon before the last slash
// belongs to a registry port, not a tag. A digest ("name@sha256:...", or "name:tag@sha256:...") is not part of either: Docker's containerd image store
// lists an image pulled by digest alone with that reference among its tags, and its repository is still "name".
func SplitRef(ref string) (repo, tag string) {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}

// Never is the never-remove list (docs/rollout/tasks-and-icons.md): what no task may put in a plan. It is derived, not typed: the manifest's tooling_images, every image a
// compose file of a service on this host names, every service's version_lock image, and (when a plan is checked) every image a container uses.
type Never struct {
	entries []neverEntry
	used    map[string]string // image ID -> a container that uses it
}

// A neverEntry protects a repository or repository:tag pattern (path.Match wildcards), or, when the pattern starts with ":", that tag of every
// repository (RollbackTag).
type neverEntry struct{ pattern, why string }

// RollbackTag is the tag hermes update gives the image a service ran before an update (internal/update), whatever the repository: a rollback needs it.
const RollbackTag = ":hermes-prev"

// Add protects a repository or repository:tag pattern (path.Match wildcards), saying why.
func (n *Never) Add(pattern, why string) { n.entries = append(n.entries, neverEntry{pattern, why}) }

// UseContainers records which images containers use, in any state.
func (n *Never) UseContainers(cts []dockeract.Container) {
	n.used = map[string]string{}
	for _, c := range cts {
		if c.ImageID != "" {
			if _, ok := n.used[c.ImageID]; !ok {
				n.used[c.ImageID] = c.Name
			}
		}
	}
}

// Used reports whether a container uses the image, and which.
func (n *Never) Used(imageID string) (string, bool) {
	c, ok := n.used[imageID]
	return c, ok
}

// ProtectsDigests reports whether an untagged image is protected by one of its digests (a compose file or version_lock that pins it by digest), or
// because a container uses it.
func (n *Never) ProtectsDigests(imageID string, digests []string) (string, bool) {
	if c, ok := n.used[imageID]; ok {
		return "a container uses it (" + c + ")", true
	}
	for _, e := range n.entries {
		for _, d := range digests {
			if ok, _ := path.Match(e.pattern, d); ok {
				return e.why + " (" + e.pattern + ")", true
			}
		}
	}
	return "", false
}

// Protects reports whether the tag of an image (ref is repository:tag, or the image ID of an untagged one) must never be removed, and why.
func (n *Never) Protects(imageID, ref string) (string, bool) {
	if c, ok := n.used[imageID]; ok {
		return "a container uses it (" + c + ")", true
	}
	repo, tag := SplitRef(ref)
	for _, e := range n.entries {
		if strings.HasPrefix(e.pattern, ":") {
			if tag != "" && ":"+tag == e.pattern {
				return e.why + " (" + e.pattern + ")", true
			}
			continue
		}
		for _, subject := range []string{ref, repo} {
			if ok, _ := path.Match(e.pattern, subject); ok {
				return e.why + " (" + e.pattern + ")", true
			}
		}
	}
	return "", false
}

// ComposeImages lists the images named by the compose files of the services on this host (home, fallback or live there), and the version_lock images,
// as never-list entries. An image that uses a variable (${TAG}) cannot be resolved here and is returned in unresolved so that it can be reported.
func ComposeImages(home string, m *manifest.Manifest, self string) (entries []neverEntry, unresolved []string) {
	ids := make([]string, 0, len(m.Services))
	for id := range m.Services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := m.Services[id]
		if !onHost(s, self) {
			continue
		}
		if s.VersionLock != nil && s.VersionLock.Image != "" {
			for _, ref := range pinnedRefs(s.VersionLock.Image) {
				entries = append(entries, neverEntry{ref, "the version_lock image of service " + id})
			}
		}
		dir := s.ComposeDir(self)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(home, dir)
		}
		for _, name := range []string{"docker-compose.yaml", "docker-compose.yml", "compose.yaml", "compose.yml", "docker-compose.override.yaml", "docker-compose.override.yml", "compose.override.yaml", "compose.override.yml"} {
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			var doc struct {
				Services map[string]struct {
					Image string `yaml:"image"`
				} `yaml:"services"`
			}
			if yaml.Unmarshal(b, &doc) != nil {
				continue
			}
			names := make([]string, 0, len(doc.Services))
			for n := range doc.Services {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				img := doc.Services[n].Image
				switch {
				case img == "":
				case strings.Contains(img, "${"):
					unresolved = append(unresolved, fmt.Sprintf("%s (%s)", img, id))
				default:
					for _, ref := range pinnedRefs(img) {
						entries = append(entries, neverEntry{ref, "named by " + filepath.Join(dir, name)})
					}
				}
			}
		}
	}
	return entries, unresolved
}

// exactRef is the reference a compose file or a version_lock names, with the tag made explicit (no tag means :latest). Such an entry protects that tag
// only, not the repository: a compose file that runs x-ci:1.2 does not make every other tag of x-ci untouchable. A reference by digest
// (repository@sha256:...) is kept as it is and protects the untagged image carrying that digest.
func exactRef(img string) (string, bool) {
	if strings.Contains(img, "@") {
		return img, true
	}
	if _, tag := SplitRef(img); tag == "" {
		return img + ":latest", true
	}
	return img, true
}

// pinnedRefs are the references that protect an image a compose file names. repository:tag@sha256:... is both its tag and its digest (Docker lists
// it as repository:tag in its tags and repository@sha256:... in its digests); any other reference is exactRef's.
func pinnedRefs(img string) []string {
	if i := strings.Index(img, "@"); i >= 0 {
		if repo, tag := SplitRef(img[:i]); tag != "" {
			return []string{img[:i], repo + img[i:]}
		}
	}
	ref, _ := exactRef(img)
	return []string{ref}
}

// onHost reports whether a service has, or may have after a promotion, containers on host.
func onHost(s manifest.Service, host string) bool {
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
