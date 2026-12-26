// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package update keeps a failover group's standby on the images its home runs (hermes #139; docs/rollout/failover.md, "Keeping the standby on the home's
// images"). The home is the reference: it is never moved, the standby follows it. A standby that runs a newer image than the home's can migrate the
// group's data forward while it serves, so that the home cannot read it back (group A's first drill, 2026-10-22: Pocket ID); one that runs an older
// image may not read the home's data at all. Following the home exactly avoids both.
//
// It pulls the home's image by its registry digest (repository@sha256:..., the exact manifest the home pulled) and tags it as the compose file
// names it. It never stops, starts or recreates a container: the standby's copies are stopped, and the next promotion's compose up starts them on
// the new image. An image the home built or loaded itself has no registry digest and is shipped instead (docker save | docker load).
package update

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
)

// Actions: what the plan says about one image, and what came of it.
const (
	Match   = "match"   // the standby holds the home's image
	Pull    = "pull"    // it does not, and the home's registry digest pulls exactly it
	Ship    = "ship"    // it does not, and compose builds it, or the home's image has no digest: no registry has it, ship it
	Unknown = "unknown" // the home runs no container of it: there is nothing to match
	Differs = "differs" // the home runs its image under another tag than this host's compose file names: a promotion would start another version
	Synced  = "synced"  // pulled, tagged and verified
	Failed  = "failed"  // the pull, the tag or the check after them did not work
)

// HomeImage is an image the home runs: its ID, and the repository@sha256 references it was pulled as.
type HomeImage struct {
	ID      string
	Digests []string
}

// Item is one image of the plan.
type Item struct {
	Service string `json:"service"` // the first service that uses it (service or service/compose service)
	Ref     string `json:"ref"`     // as the compose file names it, normalized
	HomeID  string `json:"home_id,omitempty"`
	LocalID string `json:"local_id,omitempty"` // "" when the standby does not have it
	From    string `json:"from,omitempty"`     // the repository@sha256 a pull fetches
	Action  string `json:"action"`
	Detail  string `json:"detail"`
}

// Plan is what a sync would do, or did.
type Plan struct {
	Group  string   `json:"group"`
	Home   string   `json:"home"`
	Self   string   `json:"standby"`
	Items  []Item   `json:"items"`
	Unread []string `json:"unread,omitempty"` // services whose compose project could not be read: their images are not in the plan
}

// Count is how many items have the action.
func (p Plan) Count(action string) int {
	n := 0
	for _, it := range p.Items {
		if it.Action == action {
			n++
		}
	}
	return n
}

// Actions lists every action an item of a plan can have, in the order a summary prints them.
var Actions = []string{Synced, Match, Pull, Ship, Unknown, Differs, Failed}

// Summary counts the items of every action, Unknown and Ship included: "1 synced, 6 already matched, 1 unknown". An action no item has is left out
// (synced and already matched are always said).
func (p Plan) Summary() string {
	var parts []string
	for _, a := range Actions {
		n := p.Count(a)
		switch {
		case a == Synced:
			parts = append(parts, fmt.Sprintf("%d synced", n))
		case a == Match:
			parts = append(parts, fmt.Sprintf("%d already matched", n))
		case n > 0 && a == Pull:
			parts = append(parts, fmt.Sprintf("%d to pull", n))
		case n > 0 && a == Ship:
			parts = append(parts, fmt.Sprintf("%d to ship", n))
		case n > 0 && a == Differs:
			parts = append(parts, fmt.Sprintf("%d on another tag than %s", n, p.Home))
		case n > 0:
			parts = append(parts, fmt.Sprintf("%d %s", n, a))
		}
	}
	if len(p.Unread) > 0 {
		parts = append(parts, fmt.Sprintf("%d not read", len(p.Unread)))
	}
	return strings.Join(parts, ", ")
}

// NotFollowed says why a standby's plan, the answer to the home's follow request, does not hold the image the home has just updated to (ref, as
// the compose file names it): an item of ref that did not end Synced or Match, or no item of ref at all. "" when it holds it.
func (p Plan) NotFollowed(ref string) string {
	ref = standby.Normalize(ref)
	var why []string
	seen := false
	for _, it := range p.Items {
		if standby.Normalize(it.Ref) != ref {
			continue
		}
		seen = true
		if it.Action != Synced && it.Action != Match {
			why = append(why, fmt.Sprintf("%s %s: %s", strings.ToUpper(it.Action), it.Ref, it.Detail))
		}
	}
	if !seen {
		return p.Self + " has no image " + ref + " to start (its compose file names another, or could not be read)"
	}
	return strings.Join(why, "; ")
}

// WithUpdated is home, with ref (as the compose file names it) taken to be im whatever home lists for it: the image the home has just updated
// ref's service to, which the home's catalog may not list yet (it is refreshed by the home's scans, not by the update: hermes #259). An empty ref
// or image ID leaves home as it is.
func WithUpdated(home func(ctx context.Context) (map[string]HomeImage, error), ref string, im HomeImage) func(ctx context.Context) (map[string]HomeImage, error) {
	if ref == "" || im.ID == "" {
		return home
	}
	return func(ctx context.Context) (map[string]HomeImage, error) {
		out, err := home(ctx)
		if err != nil {
			return out, err
		}
		if out == nil {
			out = map[string]HomeImage{}
		}
		out[standby.Normalize(ref)] = im
		return out, nil
	}
}

// Syncer holds what a sync reads and does. Every source is injected: the real ones are in cmd/hermes, the tests use fakes.
type Syncer struct {
	Group, Home, Self string
	// Uses are the images a promotion would start on this standby (standby.Checker.Uses).
	Uses func(ctx context.Context) ([]standby.Use, []standby.Result, error)
	// Local is this host's image ID for each image reference.
	Local func(ctx context.Context) (map[string]string, error)
	// HomeImages are the images the home's copies of the group run, by normalized reference.
	HomeImages func(ctx context.Context) (map[string]HomeImage, error)
	// Pull fetches an image by its repository@sha256 reference; Tag names it as the compose file does.
	Pull func(ctx context.Context, from string) error
	Tag  func(ctx context.Context, from, ref string) error
}

// Plan compares every image a promotion would start here with the home's, and says what a sync would do. It changes nothing.
func (s *Syncer) Plan(ctx context.Context) (Plan, error) {
	p := Plan{Group: s.Group, Home: s.Home, Self: s.Self}
	uses, unread, err := s.Uses(ctx)
	if err != nil {
		return p, err
	}
	for _, r := range unread {
		p.Unread = append(p.Unread, r.Service+": "+r.Detail)
	}
	home, err := s.HomeImages(ctx)
	if err != nil {
		return p, fmt.Errorf("asking %s which images it runs: %w", s.Home, err)
	}
	local, err := s.Local(ctx)
	if err != nil {
		return p, fmt.Errorf("listing this host's images: %w", err)
	}
	named := map[string]bool{}
	for _, u := range uses {
		named[u.Ref] = true
	}
	for _, u := range uses {
		it := Item{Service: u.Label, Ref: u.Ref, LocalID: local[u.Ref]}
		h, ok := home[u.Ref]
		it.HomeID = h.ID
		other := ""
		if !ok {
			other = strings.Join(standby.OtherTags(u.Ref, slices.Collect(maps.Keys(home)), named), " or ")
		}
		switch from := digestFor(u.Ref, h.Digests); {
		case other != "":
			it.Action, it.Detail = Differs, fmt.Sprintf("%s runs %s: the compose file here names another tag", s.Home, other)
		case !ok || h.ID == "":
			it.Action, it.Detail = Unknown, fmt.Sprintf("%s runs no container of it: nothing to match", s.Home)
		case h.ID == it.LocalID:
			it.Action, it.Detail = Match, "the same image as "+s.Home+"'s"
		case u.Built || from == "":
			it.Action, it.Detail = Ship, fmt.Sprintf("%s built or loaded its image itself (no registry digest): ship that image here with docker save | docker load", s.Home)
		default:
			it.Action, it.From = Pull, from
			if it.LocalID == "" {
				it.Detail = "not here: pull " + s.Home + "'s image"
			} else {
				it.Detail = "another image here: pull " + s.Home + "'s"
			}
		}
		p.Items = append(p.Items, it)
	}
	return p, nil
}

// Apply pulls and tags each image the plan says to pull, then lists the images again and checks that each one is now the home's. It goes on past a
// failure (the pulls are independent and change no container) and returns the plan with what came of each; record is told of each pulled image.
func (s *Syncer) Apply(ctx context.Context, p Plan, record func(Item)) (Plan, error) {
	pulled := false
	for i := range p.Items {
		it := &p.Items[i]
		if it.Action != Pull {
			continue
		}
		if err := s.Pull(ctx, it.From); err != nil {
			// Docker's containerd image store gives a built or loaded image a name@sha256 digest too, so a digest does not prove a registry has it
			// (rootiest-hub:latest). A pull by digest is content-addressed: it fails, it never fetches another image.
			it.Action, it.Detail = Failed, fmt.Sprintf("pulling %s: %s (if %s built or loaded this image itself, ship it instead: docker save | docker load)", it.From, oneLine(err), s.Home)
		} else if as := tagAs(it.Ref); as == "" {
			pulled = true // the ref pins a digest and names no tag: the pull is all compose needs
		} else if err := s.Tag(ctx, it.From, as); err != nil {
			it.Action, it.Detail = Failed, "tagging "+it.From+" as "+as+": "+oneLine(err)
		} else {
			pulled = true
		}
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
	}
	if !pulled {
		s.report(p, record)
		return p, nil
	}
	local, err := s.Local(ctx)
	if err != nil {
		return p, fmt.Errorf("listing this host's images after the pulls: %w", err)
	}
	for i := range p.Items {
		it := &p.Items[i]
		if it.Action != Pull {
			continue
		}
		was := it.LocalID
		it.LocalID = local[it.Ref]
		if it.LocalID == it.HomeID {
			it.Action = Synced
			if was == "" {
				it.Detail = "pulled " + s.Home + "'s image"
			} else {
				it.Detail = fmt.Sprintf("pulled %s's image (it was %s here)", s.Home, Short(was))
			}
		} else {
			it.Action = Failed
			it.Detail = fmt.Sprintf("pulled %s but %s is %s here, not %s's %s (another platform?)", it.From, it.Ref, Short(it.LocalID), s.Home, Short(it.HomeID))
		}
	}
	s.report(p, record)
	return p, nil
}

func (s *Syncer) report(p Plan, record func(Item)) {
	if record == nil {
		return
	}
	for _, it := range p.Items {
		if it.Action == Synced || it.Action == Failed {
			record(it)
		}
	}
}

// digestFor is the home's repository@sha256 reference of ref's repository ("" when it has none: the image was built or loaded, not pulled).
func digestFor(ref string, digests []string) string {
	want := imageref.Name(ref)
	for _, d := range digests {
		if imageref.Digest(d) != "" && imageref.Name(d) == want {
			return d
		}
	}
	return ""
}

// tagAs is what a pulled image is tagged as for the compose file's ref: ref itself, or for a ref that pins a digest its repository:tag (Docker
// refuses a tag with a digest, and compose finds a pinned image by its digest alone); "" for a ref that pins a digest and names no tag.
func tagAs(ref string) string {
	repo, tag, digest := imageref.Split(ref)
	switch {
	case digest == "":
		return ref
	case tag == "":
		return ""
	}
	return repo + ":" + tag
}

// Short is an image ID as Docker prints it.
func Short(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	if id == "" {
		return "-"
	}
	return id
}

func oneLine(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 220 {
		s = s[:220] + "..."
	}
	return s
}
