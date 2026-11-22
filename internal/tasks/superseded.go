// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
)

// planSuperseded plans prune's fourth kind (docs/tasks.md): tagged images that a newer image of the same repository has replaced here. An image is planned
// only when all of these hold:
//
//   - no container uses it, in any state, and none of its tags is on the never-remove list (tooling_images, a compose file, version_lock): such an
//     image is left alone quietly, as the CI rule leaves a used tag, so the second guard never has to stop the run for it;
//   - all of its tags are of one repository, and a container on this host (running or stopped) runs an image of that repository built later than
//     it. A repository no container runs (a helper such as restic-backup or eclipse-mosquitto, a retired runner) is never named, however old;
//   - it was built before cutoff (a zero build time is unknown, and kept);
//   - a rule before it has not planned it already;
//   - it is not one of the keep newest such images of its repository, which stay as rollback points.
//
// Every tag of a planned image is planned, so the image goes and its size is counted once, on its last tag. rollback counts the images kept as
// rollback points.
func planSuperseded(imgs []dockeract.Image, cts []dockeract.Container, never *Never, planned map[string]bool, cutoff time.Time, keep int,
	age time.Duration) (items []Item, rollback int) {
	byID := map[string]dockeract.Image{}
	for _, im := range imgs {
		byID[im.ID] = im
	}
	// The newest build of each repository a container runs, and the container that runs it.
	type runner struct {
		built time.Time
		name  string
	}
	newest := map[string]runner{}
	for _, c := range cts {
		im, ok := byID[c.ImageID]
		if !ok {
			continue
		}
		for _, repo := range containerRepos(c, im) {
			if r, ok := newest[repo]; !ok || im.Created.After(r.built) {
				newest[repo] = runner{im.Created, c.Name}
			}
		}
	}
	staticOnly := &Never{entries: never.entries}
	cands := map[string][]dockeract.Image{}
	for _, im := range imgs {
		if len(im.Tags) == 0 || planned[im.ID] || im.Created.IsZero() || !im.Created.Before(cutoff) {
			continue
		}
		if _, used := never.Used(im.ID); used {
			continue
		}
		repo := oneRepo(im.Tags)
		if repo == "" {
			continue
		}
		r, ok := newest[repo]
		if !ok || !im.Created.Before(r.built) {
			continue
		}
		protected := false
		for _, t := range im.Tags {
			if _, bad := staticOnly.Protects(im.ID, t); bad {
				protected = true
				break
			}
		}
		if !protected {
			cands[repo] = append(cands[repo], im)
		}
	}
	repos := make([]string, 0, len(cands))
	for repo := range cands {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	for _, repo := range repos {
		list := cands[repo]
		sort.SliceStable(list, func(i, j int) bool { return list[i].Created.After(list[j].Created) })
		if keep > 0 {
			k := keep
			if k > len(list) {
				k = len(list)
			}
			rollback += k
			list = list[k:]
		}
		r := newest[repo]
		for _, im := range list {
			tags := append([]string(nil), im.Tags...)
			sort.Strings(tags)
			why := fmt.Sprintf("superseded: %s runs a newer %s image; this one was built %s, more than %s ago", r.name, repo, im.Created.UTC().Format("2006-01-02"), age)
			for i, t := range tags {
				it := Item{Kind: "image", ID: t, Reason: why}
				if i == len(tags)-1 {
					it.Bytes = im.Size
				}
				items = append(items, it)
			}
			planned[im.ID] = true
		}
	}
	return items, rollback
}

// containerRepos is the repositories of the image a container runs: its image's tags, or for an image that has lost its tags the reference the
// container was started with (without a digest), unless that is an image ID.
func containerRepos(c dockeract.Container, im dockeract.Image) []string {
	var out []string
	for _, t := range im.Tags {
		repo, _ := SplitRef(t)
		out = append(out, repo)
	}
	if len(out) > 0 {
		return out
	}
	ref := c.Image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if ref == "" || strings.HasPrefix(ref, "sha256:") || isHexID(ref) {
		return nil
	}
	repo, _ := SplitRef(ref)
	return []string{repo}
}

// oneRepo is the repository all the tags belong to, or "" when they name more than one.
func oneRepo(tags []string) string {
	var repo string
	for _, t := range tags {
		r, _ := SplitRef(t)
		if repo != "" && r != repo {
			return ""
		}
		repo = r
	}
	return repo
}

// isHexID reports whether ref is a bare image ID or a prefix of one (12 to 64 lowercase hex characters).
func isHexID(ref string) bool {
	if len(ref) < 12 || len(ref) > 64 {
		return false
	}
	for _, r := range ref {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}
