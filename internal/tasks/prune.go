// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// PruneSettings are the prune task's settings with defaults filled in.
type PruneSettings struct {
	CIImageTags         []string
	Dangling            bool
	BuildCacheOlderThan time.Duration
	// SupersededOlderThan turns on the superseded-tags kind (0, the default, leaves it off): tagged images of a repository a container here runs a
	// newer image of, built longer ago than this. SupersededKeep of them, the newest, stay per repository as rollback points.
	SupersededOlderThan time.Duration
	SupersededKeep      int
	// OrphanedOlderThan turns on the orphaned kind (0, the default, leaves it off): pulled images of a repository no container here runs, built longer
	// ago than this.
	OrphanedOlderThan time.Duration
}

// PruneSettingsFrom resolves the manifest's settings.
func PruneSettingsFrom(c manifest.PruneConfig) (PruneSettings, error) {
	s := PruneSettings{CIImageTags: c.CIImageTags, Dangling: c.DanglingImages == nil || *c.DanglingImages}
	age := c.BuildCacheOlderThan
	if age == "" {
		age = manifest.DefaultBuildCacheOlderThan
	}
	var err error
	if s.BuildCacheOlderThan, err = time.ParseDuration(age); err != nil {
		return s, fmt.Errorf("build_cache_older_than: %w", err)
	}
	if c.SupersededOlderThan != "" {
		if s.SupersededOlderThan, err = time.ParseDuration(c.SupersededOlderThan); err != nil {
			return s, fmt.Errorf("superseded_older_than: %w", err)
		}
	}
	if c.OrphanedOlderThan != "" {
		if s.OrphanedOlderThan, err = time.ParseDuration(c.OrphanedOlderThan); err != nil {
			return s, fmt.Errorf("orphaned_older_than: %w", err)
		}
	}
	s.SupersededKeep = manifest.DefaultSupersededKeep
	if c.SupersededKeep != nil {
		s.SupersededKeep = *c.SupersededKeep
	}
	return s, nil
}

// Prune removes, and only removes: tags of CI image repositories other than :latest that no container uses, untagged images that nothing uses,
// unused build cache older than a limit, (when set) old images of a repository that a container here runs a newer image of, and (when set) old pulled
// images of a repository that no container here runs. Every kind is a closed set: there is no "all unused images" mode (docs/rollout/tasks-and-icons.md, rule 1). It replaces ci-prune.sh,
// the prune part of maintain.sh and Iolaus's `docker image prune -af`.
type Prune struct {
	Docker dockeract.API
	Set    PruneSettings
	// Static returns the never-remove entries that do not depend on running containers: tooling_images, compose images, version_lock images. It is called
	// at every plan, so an edited compose file is seen. unresolved lists compose images with variables, which cannot be protected and are reported.
	Static func() (entries []neverEntry, unresolved []string)
	Now    func() time.Time
}

func (p *Prune) Name() string { return "prune" }

func (p *Prune) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Prune) never(cts []dockeract.Container) (*Never, []string) {
	n := &Never{}
	var unresolved []string
	if p.Static != nil {
		var e []neverEntry
		e, unresolved = p.Static()
		n.entries = e
	}
	n.UseContainers(cts)
	return n, unresolved
}

func matchesAny(patterns []string, repo string) (string, bool) {
	for _, pat := range patterns {
		if ok, _ := path.Match(pat, repo); ok {
			return pat, true
		}
	}
	return "", false
}

// Plan lists what would be removed now. It aborts, with an error and no plan, if anything in it is on the never-remove list.
func (p *Prune) Plan(ctx context.Context) (Plan, error) {
	imgs, err := p.Docker.Images(ctx)
	if err != nil {
		return Plan{}, err
	}
	cts, err := p.Docker.Containers(ctx)
	if err != nil {
		return Plan{}, err
	}
	never, unresolved := p.never(cts)

	var items []Item
	var skippedInUse int
	var tags, dangling, cache int
	planned := map[string]bool{} // images a rule above already planned, so a later rule does not plan them twice

	// 1. Tags of CI image repositories other than :latest.
	for _, im := range imgs {
		var cand []string
		var pat string
		for _, t := range im.Tags {
			repo, tag := SplitRef(t)
			// :hermes-prev is a rollback point (RollbackTag), not a per-commit tag: left alone quietly, as a used tag is.
			if m, ok := matchesAny(p.Set.CIImageTags, repo); ok && tag != "latest" && ":"+tag != RollbackTag {
				cand, pat = append(cand, t), m
			}
		}
		_, used := never.Used(im.ID)
		if used && len(cand) == len(im.Tags) && len(cand) > 0 {
			// Docker refuses to remove the last tag of an image a container uses, so one tag stays.
			cand = cand[:len(cand)-1]
			skippedInUse++
		}
		if len(cand) == 0 {
			continue
		}
		// The image goes (and its size is freed) only when every one of its tags is planned and nothing uses it; otherwise it is an untag.
		whole := len(cand) == len(im.Tags) && !used
		for i, t := range cand {
			it := Item{Kind: "image", ID: t, Reason: "per-commit CI tag (matches " + pat + ")"}
			switch {
			case !whole:
				it.Reason += "; untag only, the image stays"
			case i == len(cand)-1:
				it.Bytes = im.Size
			}
			items = append(items, it)
		}
		tags += len(cand)
		planned[im.ID] = true
	}

	// 2. Untagged images nothing uses. "Untagged" is Docker's own meaning (what `docker images -f dangling=true` lists, what `docker image prune` removes):
	// no tags, whatever digests it still carries. An image that a compose file or version_lock pins by digest is kept, quietly: that is expected, not a bad setting.
	var keptByName int
	if p.Set.Dangling {
		for _, im := range imgs {
			if len(im.Tags) > 0 {
				continue
			}
			if _, used := never.Used(im.ID); used {
				skippedInUse++
				continue
			}
			if _, named := never.ProtectsDigests(im.ID, im.Digests); named {
				keptByName++
				continue
			}
			reason := "untagged and unused"
			if len(im.Digests) > 0 {
				reason += " (only its digest remains: " + im.Digests[0] + ")"
			}
			items = append(items, Item{Kind: "image", ID: im.ID, Reason: reason, Bytes: im.Size})
			dangling++
		}
	}

	// 3. Unused build cache not used for the limit. A record that a kept record builds on cannot be removed (BuildKit refuses), so it is not planned;
	// it becomes removable once the records that build on it age out. Planning it would only overstate what the run frees.
	var cacheHeld int
	if p.Set.BuildCacheOlderThan > 0 {
		records, err := p.Docker.BuildCache(ctx)
		if err != nil {
			return Plan{}, err
		}
		cutoff := p.now().Add(-p.Set.BuildCacheOlderThan)
		sort.Slice(records, func(i, j int) bool { return records[i].ID < records[j].ID })
		var deletable []dockeract.CacheRecord
		deletable, cacheHeld = removableCache(records, cutoff)
		for _, r := range deletable {
			items = append(items, Item{Kind: "build-cache", ID: r.ID, Reason: fmt.Sprintf("unused for more than %s", p.Set.BuildCacheOlderThan), Bytes: r.Size})
			cache++
		}
	}

	// 4. Superseded tags (off unless set): see planSuperseded.
	var superseded, rollback int
	if p.Set.SupersededOlderThan > 0 {
		var sitems []Item
		sitems, rollback = planSuperseded(imgs, cts, never, planned, p.now().Add(-p.Set.SupersededOlderThan), p.Set.SupersededKeep, p.Set.SupersededOlderThan)
		for _, it := range sitems {
			items = append(items, it)
			superseded++
		}
	}

	// 5. Orphaned images (off unless set): see planOrphaned.
	var orphaned int
	if p.Set.OrphanedOlderThan > 0 {
		oitems := planOrphaned(imgs, cts, never, planned, p.Set.CIImageTags, p.now().Add(-p.Set.OrphanedOlderThan), p.Set.OrphanedOlderThan)
		for _, it := range oitems {
			items = append(items, it)
			orphaned++
		}
	}

	// The second guard: a plan that names anything on the never-remove list is a bug or a bad setting, and the whole run stops.
	byID := map[string]dockeract.Image{}
	for _, im := range imgs {
		byID[im.ID] = im
	}
	staticOnly := &Never{entries: never.entries}
	for _, it := range items {
		if it.Kind != "image" {
			continue
		}
		id, ref := imageOf(it.ID, imgs)
		why, bad := staticOnly.Protects(id, ref)
		if !bad && id == ref { // untagged: its digests can name it too
			why, bad = staticOnly.ProtectsDigests(id, byID[id].Digests)
		}
		if bad {
			return Plan{}, fmt.Errorf("refusing to plan: %s is on the never-remove list (%s); nothing was removed. Fix ci_image_tags or tooling_images", it.ID, why)
		}
	}

	freed := freedByKind(items)
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Kind != items[j].Kind {
			return items[i].Kind < items[j].Kind
		}
		return items[i].ID < items[j].ID
	})
	note := fmt.Sprintf("%d CI tags, %d untagged images, %d build cache records", tags, dangling, cache)
	if p.Set.SupersededOlderThan > 0 {
		note += fmt.Sprintf(", %d superseded tags", superseded)
		if rollback > 0 {
			note += fmt.Sprintf(" (%d older images kept as rollback points)", rollback)
		}
	}
	if p.Set.OrphanedOlderThan > 0 {
		note += fmt.Sprintf(", %d orphaned tags", orphaned)
	}
	if freed != "" {
		note += "; frees " + freed
	}
	if skippedInUse > 0 {
		note += fmt.Sprintf("; %d left alone because a container uses them", skippedInUse)
	}
	if cacheHeld > 0 {
		note += fmt.Sprintf("; %d old cache records kept because newer ones build on them", cacheHeld)
	}
	if keptByName > 0 {
		note += fmt.Sprintf("; %d untagged images kept because a compose file or version_lock pins them by digest", keptByName)
	}
	if len(unresolved) > 0 {
		note += fmt.Sprintf("; %d compose images use variables and cannot be protected by name (%s)", len(unresolved), unresolved[0])
	}
	return Plan{Items: items, Note: note}, nil
}

// freedByKind says what a plan frees, in all and per kind ("1.2 GB: superseded 800.0 MB, build cache 400.0 MB"), so that a plan answers what would
// free space here. A kind is named from the reason of its items; an untag frees nothing and is not counted. "" when the plan frees nothing.
func freedByKind(items []Item) string {
	kinds := []string{"CI tags", "untagged", "build cache", "superseded", "orphaned"}
	by := map[string]int64{}
	var total int64
	for _, it := range items {
		k := "untagged"
		switch {
		case it.Kind == "build-cache":
			k = "build cache"
		case strings.HasPrefix(it.Reason, "per-commit CI tag"):
			k = "CI tags"
		case strings.HasPrefix(it.Reason, "superseded: "):
			k = "superseded"
		case strings.HasPrefix(it.Reason, "orphaned: "):
			k = "orphaned"
		}
		by[k] += it.Bytes
		total += it.Bytes
	}
	if total == 0 {
		return ""
	}
	var parts []string
	for _, k := range kinds {
		if by[k] > 0 {
			parts = append(parts, k+" "+human(by[k]))
		}
	}
	return human(total) + ": " + strings.Join(parts, ", ")
}

// removableCache picks the build cache records a prune can actually remove: old enough and unused, and not a parent of a record that stays (that
// parent must stay too, and so on up the chain). held counts the old, unused records kept only for that reason.
func removableCache(records []dockeract.CacheRecord, cutoff time.Time) (remove []dockeract.CacheRecord, held int) {
	cand := map[string]bool{}
	for _, r := range records {
		if !r.InUse && r.LastUsed.Before(cutoff) {
			cand[r.ID] = true
		}
	}
	eligible := len(cand)
	for changed := true; changed; {
		changed = false
		for _, r := range records {
			if cand[r.ID] {
				continue
			}
			for _, par := range r.Parents {
				if cand[par] {
					delete(cand, par)
					changed = true
				}
			}
		}
	}
	for _, r := range records {
		if cand[r.ID] {
			remove = append(remove, r)
		}
	}
	return remove, eligible - len(remove)
}

// imageOf finds the image ID and reference of a planned item (a tag, or an ID of an untagged image).
func imageOf(id string, imgs []dockeract.Image) (imageID, ref string) {
	for _, im := range imgs {
		if im.ID == id {
			return im.ID, id
		}
		for _, t := range im.Tags {
			if t == id {
				return im.ID, t
			}
		}
	}
	return "", id
}

// Apply removes what the plan lists, re-checking just before each removal what Docker would also refuse. A tag that is already gone or an image that
// gained a container meanwhile is skipped, not failed.
func (p *Prune) Apply(ctx context.Context, plan Plan) ([]Outcome, error) {
	cts, err := p.Docker.Containers(ctx)
	if err != nil {
		return nil, err
	}
	imgs, err := p.Docker.Images(ctx)
	if err != nil {
		return nil, err
	}
	never, _ := p.never(cts)
	out := make([]Outcome, len(plan.Items))
	var cacheIdx []int
	for i, it := range plan.Items {
		switch it.Kind {
		case "image":
			id, ref := imageOf(it.ID, imgs)
			if id == "" {
				out[i] = Outcome{State: state.ItemSkipped, Err: "already gone"}
				continue
			}
			why, bad := never.Protects(id, ref)
			if !bad && id == ref {
				for _, im := range imgs {
					if im.ID == id {
						why, bad = never.ProtectsDigests(id, im.Digests)
					}
				}
			}
			if bad && !isUntag(imgs, id, ref) {
				out[i] = Outcome{State: state.ItemSkipped, Err: "protected now: " + why}
				continue
			}
			switch err := p.Docker.RemoveImage(ctx, it.ID); {
			case err == nil:
				out[i] = Outcome{State: state.ItemDone}
			case errors.Is(err, dockeract.ErrInUse):
				out[i] = Outcome{State: state.ItemSkipped, Err: "in use: " + err.Error()}
			case errors.Is(err, dockeract.ErrNotFound):
				out[i] = Outcome{State: state.ItemSkipped, Err: "already gone"}
			default:
				out[i] = Outcome{State: state.ItemFailed, Err: err.Error()}
			}
		case "build-cache":
			cacheIdx = append(cacheIdx, i)
		default:
			out[i] = Outcome{State: state.ItemFailed, Err: "unknown kind " + it.Kind}
		}
	}
	if len(cacheIdx) > 0 {
		res, err := p.Docker.PruneBuildCache(ctx, p.Set.BuildCacheOlderThan)
		deleted := map[string]bool{}
		for _, d := range res.Deleted {
			deleted[d] = true
		}
		for _, i := range cacheIdx {
			switch {
			case err != nil:
				out[i] = Outcome{State: state.ItemFailed, Err: err.Error()}
			case deleted[plan.Items[i].ID]:
				out[i] = Outcome{State: state.ItemDone}
			default:
				out[i] = Outcome{State: state.ItemSkipped, Err: "no longer eligible (used again, or already gone)"}
			}
		}
	}
	return out, nil
}

// isUntag reports whether removing ref only drops a tag: the image has other tags, so it stays and a container using it is not affected.
func isUntag(imgs []dockeract.Image, id, ref string) bool {
	for _, im := range imgs {
		if im.ID == id && len(im.Tags) > 1 {
			for _, t := range im.Tags {
				if t == ref {
					return true
				}
			}
		}
	}
	return false
}
