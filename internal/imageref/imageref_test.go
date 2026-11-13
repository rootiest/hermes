// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package imageref

import "testing"

func TestSplitCutsTheDigestBeforeTheTag(t *testing.T) {
	const d = "sha256:30777c91aa"
	for _, c := range []struct{ ref, repo, tag, digest, name string }{
		{"gitea/gitea", "gitea/gitea", "", "", "gitea/gitea"},
		{"gitea/gitea:28.2.0", "gitea/gitea", "28.2.0", "", "gitea/gitea"},
		{"gitea/gitea@" + d, "gitea/gitea", "", d, "gitea/gitea"},
		{"gitea/gitea:28.2.0@" + d, "gitea/gitea", "28.2.0", d, "gitea/gitea"},
		{"postgres", "postgres", "", "", "postgres"},
		{"docker.io/library/postgres:16@" + d, "docker.io/library/postgres", "16", d, "postgres"},
		{"docker.io/vaultwarden/server:1.37.4@" + d, "docker.io/vaultwarden/server", "1.37.4", d, "vaultwarden/server"},
		{"ghcr.io/pocket-id/pocket-id:v2.19.1@" + d, "ghcr.io/pocket-id/pocket-id", "v2.19.1", d, "ghcr.io/pocket-id/pocket-id"},
		{"localhost:5000/app", "localhost:5000/app", "", "", "localhost:5000/app"},
		{"localhost:5000/app:v1", "localhost:5000/app", "v1", "", "localhost:5000/app"},
		{"localhost:5000/app@" + d, "localhost:5000/app", "", d, "localhost:5000/app"},
		{"localhost:5000/team/app:v1@" + d, "localhost:5000/team/app", "v1", d, "localhost:5000/team/app"},
		{"", "", "", "", ""},
	} {
		repo, tag, digest := Split(c.ref)
		if repo != c.repo || tag != c.tag || digest != c.digest {
			t.Errorf("Split(%q) = %q, %q, %q; want %q, %q, %q", c.ref, repo, tag, digest, c.repo, c.tag, c.digest)
		}
		if got := Repo(c.ref); got != c.repo {
			t.Errorf("Repo(%q) = %q, want %q", c.ref, got, c.repo)
		}
		if got := Name(c.ref); got != c.name {
			t.Errorf("Name(%q) = %q, want %q", c.ref, got, c.name)
		}
		if got := Digest(c.ref); got != c.digest {
			t.Errorf("Digest(%q) = %q, want %q", c.ref, got, c.digest)
		}
	}
}
