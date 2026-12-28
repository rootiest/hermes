// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/imagever"
)

// ErrCannotAsk is a host whose Docker cannot ask the registry what a tag points at (`docker buildx imagetools inspect --format` is missing: an old
// Docker, Iolaus's). Such a service is UNKNOWN, never taken for an image built here.
var ErrCannotAsk = errors.New("this host's Docker cannot ask the registry (docker buildx imagetools inspect --format is missing)")

// resolveBudget is how many tags of a moving tag's family are asked for their digest, newest first, to tell which version an image is.
const resolveBudget = 20

// Newer is a newer version an update did not take, and why (docs/rollout/failover.md, "Newer versions").
type Newer struct {
	Version string `json:"version"`
	Level   string `json:"level"` // patch, minor or major, from the version that runs
	Why     string `json:"why"`
	Notes   string `json:"notes,omitempty"` // where to read about it (ReleaseNotes)
	// Security is the newest release up to this one whose notes speak of security fixes ("" none): a hint, from the project's forge.
	Security string `json:"security,omitempty"`
}

// versionInfo is what the registry's tag list says about the version a service runs.
type versionInfo struct {
	tag      string // the tag the compose file names ("latest" when it names none)
	releases []imagever.V
	moving   bool         // the tag follows releases (latest, v3) rather than naming one
	cur      imagever.V   // the version that runs
	curOK    bool         // cur is known
	newer    []imagever.V // releases newer than cur, in its scheme, newest first
	err      error        // the tag list could not be read
	pinned   bool         // the compose file pins a digest (name:tag@sha256:...): compose starts that image, whatever the tag points at
}

// versions reads the registry's tags for the service's image; nil when the planner looks at no versions (no Tags source).
func (h *HomePlanner) versions(ctx context.Context, ref string, run Running) *versionInfo {
	if h.Tags == nil {
		return nil
	}
	_, tag, _ := imageref.Split(ref)
	if tag == "" {
		tag = "latest"
	}
	vi := &versionInfo{tag: tag, pinned: imageref.Digest(ref) != ""}
	tags, err := h.Tags(ctx, ref)
	if err != nil {
		vi.err = err
		return vi
	}
	vi.releases = imagever.Releases(tags)
	vi.moving = imagever.Moving(tag, vi.releases)
	if !vi.moving {
		vi.cur, vi.curOK = imagever.Parse(tag)
	} else {
		vi.cur, vi.curOK = h.resolve(ctx, ref, vi, run.Digests)
		if !vi.curOK {
			// the image's version label, only when it reads as a version of the tag's family (mongo's says 24.04, mollysocket's nightly)
			if v, ok := imagever.Parse(run.Version); ok && !v.PreRelease() {
				fam := imagever.Family(tag, vi.releases)
				if len(fam) > 0 && fam[0].SameScheme(v) {
					vi.cur, vi.curOK = v, true
				}
			}
		}
	}
	if vi.curOK {
		vi.newer = imagever.Newer(vi.cur, vi.releases)
	}
	return vi
}

// resolve is the release of a moving tag's family that has one of the digests (an image's repository@sha256 references, or a bare sha256:...):
// the family's newest tags are asked for theirs, up to resolveBudget.
func (h *HomePlanner) resolve(ctx context.Context, ref string, vi *versionInfo, digests []string) (imagever.V, bool) {
	if h.TagDigest == nil || len(digests) == 0 {
		return imagever.V{}, false
	}
	want := map[string]bool{}
	for _, d := range digests {
		if dg := imageref.Digest(d); dg != "" {
			want[dg] = true
		} else {
			want[d] = true
		}
	}
	for i, r := range imagever.Family(vi.tag, vi.releases) {
		if i >= resolveBudget {
			break
		}
		d, err := h.TagDigest(ctx, ref, r.Tag)
		if err != nil {
			continue
		}
		if want[d] {
			return r, true
		}
	}
	return imagever.V{}, false
}

// shown is the version that runs, as the plan prints it.
func (vi *versionInfo) shown() string {
	if vi == nil || !vi.curOK {
		return ""
	}
	return vi.cur.Tag
}

// guard judges a moving tag that points at another image now (from): the version it points at must be a release inside the range (unset: the
// same major) of the version that runs (hermes #277: a latest that jumped a major, mongo 9.0, or moved to a nightly is reported, not applied). ok
// is false with the item's action and detail set when it is not.
func (h *HomePlanner) guard(ctx context.Context, ref string, vi *versionInfo, from, rng string, it *HomeItem) bool {
	if vi.err != nil {
		// a tag list that cannot be read (immich's machine-learning image lists more than 200,000 tags): a tag that is a version itself keeps the
		// image within its numbers (v3 within major 3, 1.7 within 1.7), which is enough for a range that asks no more; latest cannot be judged
		eff := effectiveRange(rng, true)
		need := map[string]int{imagever.Minor: 1, imagever.Patch: 2}[eff]
		if base, isVersion := imagever.Parse(vi.tag); isVersion && need > 0 && len(base.Nums) >= need {
			it.Note = fmt.Sprintf("the registry's tags: %s; the version is not read, the tag %s keeps the image inside %s", oneLine(vi.err), vi.tag, rangeName(rng, true))
			return true
		}
		it.Action, it.Detail = HomeUnknown, fmt.Sprintf("%s points at a new image, but the registry's tags could not be read to tell its version: %s (not updated)", vi.tag, oneLine(vi.err))
		return false
	}
	nv, ok := h.resolve(ctx, ref, vi, []string{from})
	if !ok {
		it.Action, it.Detail = HomeUnknown, fmt.Sprintf("%s points at an image that no release tag names (a nightly, a pre-release, or a build between releases?): its version cannot be told (not updated)", vi.tag)
		return false
	}
	it.Candidate = nv.Tag
	if !vi.curOK {
		it.Action, it.Detail = HomeUnknown, fmt.Sprintf("%s points at %s now, but the version that runs cannot be told (no release tag has its digest), so the range cannot be checked (not updated)", vi.tag, nv.Tag)
		return false
	}
	eff := effectiveRange(rng, true)
	if !imagever.InRange(vi.cur, nv, eff) {
		it.Action, it.Detail = HomeOutside, fmt.Sprintf("%s points at %s now, a %s from %s: outside %s (reported, not applied)", vi.tag, nv.Tag, imagever.Level(vi.cur, nv), vi.cur.Tag, rangeName(rng, true))
		return false
	}
	it.InRange = true
	return true
}

// effectiveRange is the range a version is judged by: the manifest's patch or minor, else for a moving tag the same major (its guard).
func effectiveRange(rng string, moving bool) string {
	switch {
	case rng == imagever.Patch || rng == imagever.Minor:
		return rng
	case rng == "" && moving:
		return imagever.Minor
	}
	return ""
}

func rangeName(rng string, moving bool) string {
	switch {
	case rng != "":
		return "update: " + rng
	case moving:
		return "the same major (update: is not set)"
	}
	return "update: (not set)"
}

// report lists the newer versions the item does not take, each with why: the newest of each level (patch, minor, major) beyond what it takes.
// lock is the service's version_lock, blocked why an in-range version is not taken ("" when it is, or none is).
func (h *HomePlanner) report(vi *versionInfo, it *HomeItem, lock, rng, blocked string) {
	if vi == nil {
		return
	}
	if vi.err != nil {
		if it.Note == "" {
			it.Note = "the registry's tags: " + oneLine(vi.err)
		}
		return
	}
	if !vi.curOK {
		return
	}
	taken := it.Action == HomeUpdate && it.Candidate != ""
	var takenV imagever.V
	if taken {
		takenV, _ = imagever.Parse(it.Candidate)
	}
	seen := map[string]bool{}
	for _, n := range vi.newer {
		lvl := imagever.Level(vi.cur, n)
		if seen[lvl] || (taken && imagever.Compare(n, takenV) <= 0) {
			continue
		}
		seen[lvl] = true
		it.Newer = append(it.Newer, Newer{Version: n.Tag, Level: lvl, Why: h.whyNot(vi, n, lock, rng, blocked)})
	}
	slices.SortStableFunc(it.Newer, func(a, b Newer) int {
		va, _ := imagever.Parse(a.Version)
		vb, _ := imagever.Parse(b.Version)
		return imagever.Compare(vb, va)
	})
}

func (h *HomePlanner) whyNot(vi *versionInfo, n imagever.V, lock, rng, blocked string) string {
	base, isVersion := imagever.Parse(vi.tag)
	switch {
	case lock != "":
		return "version_lock pins " + lock
	case rng == imagever.None:
		return "update: none (updated by hand)"
	case vi.moving && isVersion && !n.Extends(base):
		return "outside the tag " + vi.tag + " the compose file names"
	case rng == "" && !vi.moving:
		return "update: is not set (the compose file's tag is kept)"
	case rng == "" && vi.pinned:
		return "update: is not set (the compose file's digest pin is kept)"
	case !imagever.InRange(vi.cur, n, effectiveRange(rng, vi.moving)):
		return fmt.Sprintf("a %s: outside %s", imagever.Level(vi.cur, n), rangeName(rng, vi.moving))
	case blocked != "":
		return "in range, not taken: " + blocked
	}
	return "in range"
}

// HoldMove keeps an update that would move the compose file's tag from being taken (why: a backup's compose file could not follow it): the item
// is NOFOLLOW and its candidate is reported among the newer versions not taken, with why.
func (it *HomeItem) HoldMove(why string) {
	if it.Action != HomeUpdate || it.To == "" {
		return
	}
	lvl := ""
	if cur, ok := imagever.Parse(it.Current); ok {
		if cand, ok := imagever.Parse(it.Candidate); ok {
			lvl = imagever.Level(cur, cand)
		}
	}
	it.Newer = append([]Newer{{Version: it.Candidate, Level: lvl, Why: "in range, not taken: " + why, Notes: it.ReleaseNotes}}, it.Newer...)
	it.Action, it.Detail = HomeNoFollow, why+" (not updated)"
	it.To, it.File, it.Written, it.ReleaseNotes = "", "", "", ""
}
