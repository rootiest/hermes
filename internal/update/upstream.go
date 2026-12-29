// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/forge"
	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/imagever"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
)

// Forge is what the planner asks a project's forge (forge.Client).
type Forge interface {
	Releases(ctx context.Context, r forge.Repo) ([]forge.Release, error)
	Advisories(ctx context.Context, r forge.Repo) ([]forge.Advisory, error)
}

// Advisory is a published security advisory that covers the version that runs.
type Advisory struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	URL      string `json:"url"`
	Fixed    string `json:"fixed,omitempty"` // the version that fixes it, as its author wrote it
	// Unclear says its range could not be read, so a person has to look (only a recent high or critical one is listed then).
	Unclear bool `json:"unclear,omitempty"`
	// Taken says the version this plan's update takes is not covered any more.
	Taken bool `json:"taken,omitempty"`
	// Accepted is the reason the manifest gives for living with it (accepted_advisories). It holds only while no fix is named (Settled).
	Accepted string `json:"accepted,omitempty"`
}

// Settled says the manifest accepts the advisory and its author names no version that fixes it, so there is nothing to do about it.
func (a Advisory) Settled() bool {
	return a.Accepted != "" && !strings.ContainsAny(a.Fixed, "0123456789")
}

// unclearFor is how long an advisory whose range cannot be read is listed: an old one is about versions long gone.
const unclearFor = 30 * 24 * time.Hour

// askUpstream adds what the project's forge says: for an image built here, the releases newer than the one it is built from; for any image, the
// newer versions whose notes speak of security fixes, and the advisories that cover the version that runs. The repository is the manifest's
// upstream, else, for an image from a registry, the one its source label names. It changes nothing about what the update does.
func (h *HomePlanner) askUpstream(ctx context.Context, u standby.Use, run Running, vi *versionInfo, it *HomeItem) {
	if h.Forge == nil {
		return
	}
	said := ""
	if h.Upstream != nil {
		said = h.Upstream(u.Service, u.Compose)
	}
	built := it.Action == HomeBuilt
	if said == "" && !built {
		said = run.Source // a built image's label may be its base image's
	}
	repo, ok := forge.ParseRepo(said)
	if !ok {
		return
	}
	cur, known := imagever.V{}, false
	switch {
	case built:
		it.Note = "" // that no registry has it is no news
		_, tag, _ := imageref.Split(u.Ref)
		if cur, known = imagever.Parse(tag); !known {
			cur, known = imagever.Parse(run.Version) // latest: the version its base image is labeled with
		}
	case vi != nil && vi.curOK:
		cur, known = vi.cur, true
	}
	if !known {
		it.Unchecked = "the version that runs cannot be told"
		return
	}
	if built {
		it.Current = cur.Tag
	}
	if built || len(it.Newer) > 0 {
		rels, err := h.Forge.Releases(ctx, repo)
		if err != nil {
			it.Unchecked = "its releases: " + oneLine(err)
		}
		if built {
			it.Newer = newerReleases(cur, rels, repo)
		}
		markSecurity(it.Newer, cur, rels)
	}
	advs, err := h.Forge.Advisories(ctx, repo)
	if err != nil {
		it.Unchecked = "its security advisories: " + oneLine(err) // those that were read are judged all the same
	}
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	cand, takes := imagever.Parse(it.Candidate)
	takes = takes && it.Action == HomeUpdate
	for _, a := range advs {
		v, fixed := a.Affects(cur)
		unclear := v == forge.Unclear && (a.Severity == "high" || a.Severity == "critical") && now().Sub(a.Published) < unclearFor
		if v != forge.Yes && !unclear {
			continue
		}
		out := Advisory{ID: a.ID, Severity: a.Severity, Summary: strings.Join(strings.Fields(a.Summary), " "), URL: a.URL, Fixed: fixed, Unclear: unclear}
		if h.Accepted != nil {
			out.Accepted = strings.Join(strings.Fields(h.Accepted(u.Service, a.ID)), " ")
		}
		if takes {
			after, _ := a.Affects(cand)
			out.Taken = after == forge.No
		}
		it.Advisories = append(it.Advisories, out)
	}
}

// newerReleases are the newest release of each level beyond cur, newest first. The forge's tags and the image's are written differently (v3.27.3 and
// 3.27.2-1), so only the numbers are compared.
func newerReleases(cur imagever.V, rels []forge.Release, repo forge.Repo) []Newer {
	var tags []string
	for _, r := range rels {
		tags = append(tags, r.Tag)
	}
	var out []Newer
	seen := map[string]bool{}
	for _, v := range imagever.Releases(tags) {
		if len(v.Nums) != len(cur.Nums) || imagever.Compare(v, cur) <= 0 {
			continue
		}
		if l := imagever.Level(cur, v); !seen[l] {
			seen[l] = true
			out = append(out, Newer{Version: v.Tag, Level: l, Why: "built here: ship it with its own script", Notes: repo.URL() + "/releases"})
		}
	}
	return out
}

// markSecurity says, for each newer version, the newest release up to it and after cur whose notes speak of security fixes.
func markSecurity(newer []Newer, cur imagever.V, rels []forge.Release) {
	for i := range newer {
		n, ok := imagever.Parse(newer[i].Version)
		if !ok {
			continue
		}
		var best imagever.V
		for _, r := range rels {
			v, ok := imagever.Parse(r.Tag)
			if !ok || v.PreRelease() || !r.MentionsSecurity() || imagever.Compare(v, cur) <= 0 || imagever.Compare(v, n) > 0 {
				continue
			}
			if best.Tag == "" || imagever.Compare(v, best) > 0 {
				best = v
			}
		}
		newer[i].Security = best.Tag
	}
}
