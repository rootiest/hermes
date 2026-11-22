// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"strings"
	"testing"
)

func TestReleaseNotesComeFromTheFirstSourceThatHasThem(t *testing.T) {
	for _, c := range []struct{ changelog, source, ref, tag, want string }{
		{"https://example.com/pds/changelog#{version}", "https://github.com/bluesky-social/pds", "ghcr.io/bluesky-social/pds:0.4.5051", "0.4.6000", "https://example.com/pds/changelog#0.4.6000"},
		{"", "https://github.com/binwiederhier/ntfy", "binwiederhier/ntfy:v2.37.2", "v2.38.1", "https://github.com/binwiederhier/ntfy/releases"},
		{"", "git+https://github.com/Luligu/matterbridge.git", "luligu/matterbridge:1", "2", "https://github.com/Luligu/matterbridge/releases"},
		{"", "https://github.com/laurent22/joplin.git", "joplin/server:3.7.5", "3.7.6", "https://github.com/laurent22/joplin/releases"},
		{"", "https://gitea.com/gitea/runner", "docker.io/gitea/runner:6.0.0", "6.0.1", "https://gitea.com/gitea/runner/releases"},
		{"", "", "mongo:8.0.20", "9.0.1", "https://hub.docker.com/_/mongo/tags?name=9.0.1"},
		{"", "", "mattermost/mattermost-team-edition:12.1.0", "12.1.2", "https://hub.docker.com/r/mattermost/mattermost-team-edition/tags?name=12.1.2"},
		{"", "https://example.org/somewhere", "ghcr.io/librechat-ai/librechat:v0.8.8", "v0.8.9", "https://ghcr.io/librechat-ai/librechat"},
		{"", "", "quay.io/x/y:1", "2", ""},
	} {
		if got := ReleaseNotes(c.changelog, c.source, c.ref, c.tag); got != c.want {
			t.Errorf("ReleaseNotes(%q, %q, %q, %q) = %q, want %q", c.changelog, c.source, c.ref, c.tag, got, c.want)
		}
	}
}

// The plan's newer versions and its candidate carry their release notes.
func TestThePlanLinksTheReleaseNotes(t *testing.T) {
	h := versionPlanner(mmRef, "sha256:a", "", mattermost, "patch")
	h.MoveTags = true
	h.Changelog = func(string) string { return "https://docs.example/mm/{version}" }
	it := planOne(t, h)
	if it.ReleaseNotes != "https://docs.example/mm/12.1.2" {
		t.Errorf("candidate: %q", it.ReleaseNotes)
	}
	for _, n := range it.Newer {
		if !strings.HasSuffix(n.Notes, "/mm/"+n.Version) {
			t.Errorf("newer %s: %q", n.Version, n.Notes)
		}
	}
}
