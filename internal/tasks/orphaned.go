// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"fmt"
	"sort"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
)

// planOrphaned plans prune's fifth kind (docs/tasks.md): pulled images of a repository that nothing on this host runs. An image is planned only when
// all of these hold:
//
//   - it has tags, and no container uses it, in any state;
//   - it carries a registry digest, so it was pulled (or pushed) and `docker pull` brings it back. An image built here and never pushed (restic-backup, a
//     helper a script starts with docker run) has none, and is never named: removing it would need a rebuild;
//   - no container on this host (running or stopped: a standby counts) runs an image of the repository of any of its tags. Old releases of what runs
//     are the superseded kind's, with its rollback points;
//   - no tag is of a repository that matches ci_image_tags: CI images are the first kind's, and a CI job pulls :latest by name;
//   - none of its tags is on the never-remove list (tooling_images, a compose file, version_lock, the :hermes-prev rollback tag): left alone quietly, so
//     the second guard never has to stop the run for it;
//   - it was built before cutoff (a zero build time is unknown, and kept), and a rule before it has not planned it already.
//
// Every tag of a planned image is planned, so the image goes and its size is counted once, on its last tag.
func planOrphaned(imgs []dockeract.Image, cts []dockeract.Container, never *Never, planned map[string]bool, ciPatterns []string, cutoff time.Time,
	age time.Duration) []Item {
	byID := map[string]dockeract.Image{}
	for _, im := range imgs {
		byID[im.ID] = im
	}
	run := map[string]bool{} // repositories a container here runs
	for _, c := range cts {
		im := byID[c.ImageID]
		for _, repo := range containerRepos(c, im) {
			run[repo] = true
		}
	}
	staticOnly := &Never{entries: never.entries}
	var items []Item
	for _, im := range imgs {
		if len(im.Tags) == 0 || len(im.Digests) == 0 || planned[im.ID] || im.Created.IsZero() || !im.Created.Before(cutoff) {
			continue
		}
		if _, used := never.Used(im.ID); used {
			continue
		}
		keep := false
		for _, t := range im.Tags {
			repo, _ := SplitRef(t)
			_, ci := matchesAny(ciPatterns, repo)
			_, protected := staticOnly.Protects(im.ID, t)
			if run[repo] || ci || protected {
				keep = true
				break
			}
		}
		if keep {
			continue
		}
		tags := append([]string(nil), im.Tags...)
		sort.Strings(tags)
		why := fmt.Sprintf("orphaned: no container here runs %s; pulled, built %s, more than %s ago", oneRepoOr(tags), im.Created.UTC().Format("2006-01-02"), age)
		for i, t := range tags {
			it := Item{Kind: "image", ID: t, Reason: why}
			if i == len(tags)-1 {
				it.Bytes = im.Size
			}
			items = append(items, it)
		}
		planned[im.ID] = true
	}
	return items
}

// oneRepoOr names the repository of the tags, or says there are several.
func oneRepoOr(tags []string) string {
	if r := oneRepo(tags); r != "" {
		return r
	}
	return "any of its repositories"
}
