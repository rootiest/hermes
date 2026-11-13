// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package imageref splits Docker image references, [host[:port]/]path[:tag][@digest], so that every package cuts them the same way. The digest is
// cut first: sha256:... holds a colon of its own, which a cut at the last colon takes for the tag's (hermes #256).
package imageref

import "strings"

// Split is a reference's repository, tag and digest (sha256:..., without the @); tag and digest are "" when it has none. A colon before the last
// slash belongs to a registry port, not a tag.
func Split(ref string) (repo, tag, digest string) {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref, digest = ref[:i], ref[i+1:]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:], digest
	}
	return ref, "", digest
}

// Repo is a reference without its tag and digest, as it is written.
func Repo(ref string) string {
	repo, _, _ := Split(ref)
	return repo
}

// Name is a reference's repository in the short form Docker lists it in (docker.io/ and library/ dropped), so that two references to one
// repository compare equal.
func Name(ref string) string {
	return strings.TrimPrefix(strings.TrimPrefix(Repo(ref), "docker.io/"), "library/")
}

// Digest is a reference's digest (sha256:...), "" when it pins none.
func Digest(ref string) string {
	_, _, digest := Split(ref)
	return digest
}
