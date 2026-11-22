// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"net/url"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/registry"
)

// forges are the hosts whose repositories keep their release notes at <repository>/releases (GitHub, Gitea, Forgejo).
var forges = map[string]bool{"github.com": true, "gitea.com": true, "codeberg.org": true}

// ReleaseNotes is where to read about version tag of the image ref (hermes #277), from the first source that has one: the manifest's changelog
// URL ({version} is replaced with the tag; PDS has no GitHub releases), the releases of the repository the image's org.opencontainers.image.source
// label names when it is on a forge (GitHub, Gitea, Codeberg), else the registry's page of the tag (Docker Hub, ghcr.io). "" when there is none.
func ReleaseNotes(changelog, source, ref, tag string) string {
	if changelog != "" {
		return strings.ReplaceAll(changelog, "{version}", url.PathEscape(tag))
	}
	if r := forgeReleases(source); r != "" {
		return r
	}
	host, path := registry.Locate(ref)
	switch host {
	case "registry-1.docker.io":
		if name, ok := strings.CutPrefix(path, "library/"); ok {
			return "https://hub.docker.com/_/" + name + "/tags?name=" + url.QueryEscape(tag)
		}
		return "https://hub.docker.com/r/" + path + "/tags?name=" + url.QueryEscape(tag)
	case "ghcr.io":
		return "https://ghcr.io/" + path // GitHub's page of the package, with its tags
	}
	return ""
}

// forgeReleases is the releases page of a repository URL on a forge (https://github.com/o/r, git+https://github.com/o/r.git), "" otherwise.
func forgeReleases(source string) string {
	source = strings.TrimPrefix(strings.TrimSpace(source), "git+")
	u, err := url.Parse(source)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || !forges[strings.ToLower(u.Host)] {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return "https://" + strings.ToLower(u.Host) + "/" + parts[0] + "/" + strings.TrimSuffix(parts[1], ".git") + "/releases"
}
