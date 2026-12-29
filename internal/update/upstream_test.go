// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/forge"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
)

type fakeForge struct {
	rels         []forge.Release
	advs         []forge.Advisory
	relErr, aErr error
	asked        []string
}

func (f *fakeForge) Releases(_ context.Context, r forge.Repo) ([]forge.Release, error) {
	f.asked = append(f.asked, "releases "+r.String())
	return f.rels, f.relErr
}

func (f *fakeForge) Advisories(_ context.Context, r forge.Repo) ([]forge.Advisory, error) {
	f.asked = append(f.asked, "advisories "+r.String())
	return f.advs, f.aErr
}

var forgeNow = time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

func adv(id, severity, rng, patched string, age time.Duration) forge.Advisory {
	return forge.Advisory{ID: id, Severity: severity, Summary: "a  hole", URL: "https://x/" + id, Published: forgeNow.Add(-age),
		Vulns: []forge.Vuln{{Range: rng, Patched: patched}}}
}

func withForge(h *HomePlanner, f *fakeForge, upstream string) *HomePlanner {
	h.Forge, h.Upstream, h.Now = f, func(string, string) string { return upstream }, func() time.Time { return forgeNow }
	return h
}

// built makes the planner's one service an image built on the host.
func built(h *HomePlanner, ref string) *HomePlanner {
	h.Uses = func(context.Context) ([]standby.Use, []standby.Result, error) {
		return []standby.Use{{Service: "kutt", Compose: "server", Ref: ref, Built: true}}, nil, nil
	}
	return h
}

func TestABuiltImageIsComparedWithItsUpstreamsReleases(t *testing.T) {
	f := &fakeForge{
		rels: []forge.Release{{Tag: "v4.0.0"}, {Tag: "v3.3.1"}, {Tag: "v3.2.9"}, {Tag: "v3.2.8", Body: "### Security\nfixes"}, {Tag: "v3.2.7"}},
		advs: []forge.Advisory{adv("GHSA-a", "critical", ">= 3.0.0, <= 3.2.7", "", time.Hour), adv("GHSA-old", "high", "< 3.0.0", "", time.Hour)},
	}
	it := planOne(t, built(withForge(versionPlanner("kutt-server:v3.2.7-longurl", "sha256:a", "", mattermost, ""), f, "github.com/thedevs-network/kutt"), "kutt-server:v3.2.7-longurl"))
	if it.Action != HomeBuilt || it.Current != "v3.2.7-longurl" {
		t.Errorf("%s %s", it.Action, it.Current)
	}
	if got := newerOf(it); !strings.HasPrefix(got, "v4.0.0(major)") || !strings.Contains(got, "v3.3.1(minor)") || !strings.Contains(got, "v3.2.9(patch)") || strings.Contains(got, "v3.2.8") {
		t.Errorf("newer: %s", got)
	}
	for _, n := range it.Newer {
		if n.Security != "v3.2.8" || n.Notes != "https://github.com/thedevs-network/kutt/releases" {
			t.Errorf("%s: %q %q", n.Version, n.Security, n.Notes)
		}
	}
	if len(it.Advisories) != 1 || it.Advisories[0].ID != "GHSA-a" || it.Advisories[0].Summary != "a hole" {
		t.Errorf("advisories: %+v", it.Advisories)
	}
}

// A built image's source label may be its base image's, so only the manifest names its upstream; its version may come from the label (latest).
func TestABuiltImageNeedsTheManifestsUpstream(t *testing.T) {
	f := &fakeForge{}
	h := built(withForge(versionPlanner("caddy-rootiest:latest", "sha256:a", "v2.11.9", mattermost, ""), f, ""), "caddy-rootiest:latest")
	run := h.Running
	h.Running = func(ctx context.Context, a, b string) (Running, error) {
		r, err := run(ctx, a, b)
		r.Source = "https://github.com/caddyserver/caddy-docker"
		return r, err
	}
	if planOne(t, h); len(f.asked) != 0 {
		t.Errorf("asked %v", f.asked)
	}
	f.advs = []forge.Advisory{adv("GHSA-c", "high", "< 2.11.10", "2.11.10", time.Hour)}
	if it := planOne(t, withForge(h, f, "github.com/caddyserver/caddy")); it.Current != "v2.11.9" || len(it.Advisories) != 1 || it.Advisories[0].Fixed != "2.11.10" {
		t.Errorf("%s %+v", it.Current, it.Advisories)
	}
}

func TestAnAdvisoryTheUpdateFixesIsMarked(t *testing.T) {
	f := &fakeForge{advs: []forge.Advisory{adv("GHSA-fixed", "high", "< 12.1.2", "12.1.2", time.Hour), adv("GHSA-stays", "high", "< 12.2.0", "12.2.0", time.Hour)}}
	h := withForge(versionPlanner(mmRef, "sha256:a", "", mattermost, "patch"), f, "github.com/mattermost/mattermost")
	h.MoveTags = true
	it := planOne(t, h)
	if it.Action != HomeUpdate || len(it.Advisories) != 2 || !it.Advisories[0].Taken || it.Advisories[1].Taken {
		t.Errorf("%s %+v", it.Action, it.Advisories)
	}
}

func TestAnUnreadableRangeIsSaidOnlyWhileRecentAndSevere(t *testing.T) {
	f := &fakeForge{advs: []forge.Advisory{adv("GHSA-new", "critical", "current dev", "", time.Hour), adv("GHSA-old", "critical", "current dev", "", 60*24*time.Hour),
		adv("GHSA-low", "low", "current dev", "", time.Hour)}}
	it := planOne(t, withForge(versionPlanner(mmRef, "sha256:a", "", mattermost, "patch"), f, "github.com/mattermost/mattermost"))
	if len(it.Advisories) != 1 || it.Advisories[0].ID != "GHSA-new" || !it.Advisories[0].Unclear {
		t.Errorf("%+v", it.Advisories)
	}
}

// A forge that does not answer holds no update and is said.
func TestAForgeThatDoesNotAnswerIsSaidAndHoldsNothing(t *testing.T) {
	f := &fakeForge{relErr: errors.New("down"), aErr: errors.New("limit reached")}
	h := withForge(versionPlanner(mmRef, "sha256:a", "", mattermost, "patch"), f, "github.com/mattermost/mattermost")
	h.MoveTags = true
	if it := planOne(t, h); it.Action != HomeUpdate || !strings.Contains(it.Unchecked, "limit reached") {
		t.Errorf("%s %q", it.Action, it.Unchecked)
	}
}

func TestAListNotReadToItsEndIsJudgedAndSaid(t *testing.T) {
	f := &fakeForge{advs: []forge.Advisory{adv("GHSA-a", "high", "< 12.2.0", "12.2.0", time.Hour)}, aErr: errors.New("only the newest 100 were read")}
	it := planOne(t, withForge(versionPlanner(mmRef, "sha256:a", "", mattermost, "patch"), f, "github.com/mattermost/mattermost"))
	if len(it.Advisories) != 1 || !strings.Contains(it.Unchecked, "only the newest 100 were read") {
		t.Errorf("%+v %q", it.Advisories, it.Unchecked)
	}
}

func TestAnAcceptedAdvisoryIsSettledOnlyWithoutAFix(t *testing.T) {
	f := &fakeForge{advs: []forge.Advisory{adv("GHSA-none", "medium", "<= 99.0.0", "", time.Hour), adv("GHSA-word", "medium", "<= 99.0.0", "will not fix", time.Hour),
		adv("GHSA-fixed", "medium", "< 99.0.0", "99.0.0", time.Hour), adv("GHSA-other", "medium", "<= 99.0.0", "", time.Hour)}}
	h := withForge(versionPlanner(mmRef, "sha256:a", "", mattermost, "patch"), f, "github.com/mattermost/mattermost")
	h.Accepted = func(_, id string) string {
		if id == "GHSA-other" {
			return ""
		}
		return "as designed"
	}
	it := planOne(t, h)
	got := map[string]bool{}
	for _, a := range it.Advisories {
		got[a.ID] = a.Settled()
	}
	if len(got) != 4 || !got["GHSA-none"] || !got["GHSA-word"] || got["GHSA-fixed"] || got["GHSA-other"] {
		t.Errorf("settled: %v", got)
	}
}
