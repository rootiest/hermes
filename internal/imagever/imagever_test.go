// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package imagever

import (
	"slices"
	"strings"
	"testing"
)

func TestParseReadsTagsAsVersions(t *testing.T) {
	for _, c := range []struct {
		tag    string
		ok     bool
		prefix string
		nums   []int
		suffix string
	}{
		{"12.1.0", true, "", []int{12, 1, 0}, ""},
		{"v2.37.2", true, "v", []int{2, 37, 2}, ""},
		{"16.16-alpine", true, "", []int{16, 16}, "-alpine"},
		{"0.8.7-pg15-bookworm", true, "", []int{0, 8, 7}, "-pg15-bookworm"},
		{"14-vectorchord0.4.3-pgvectors0.2.0", true, "", []int{14}, "-vectorchord0.4.3-pgvectors0.2.0"},
		{"v3", true, "v", []int{3}, ""},
		{"0.4.5051", true, "", []int{0, 4, 5051}, ""},
		{"latest", false, "", nil, ""},
		{"nightly", false, "", nil, ""},
		{"sha-1234abc", false, "", nil, ""},
		{"1.2.3.4.5", false, "", nil, ""},
		{"1.2alpine", false, "", nil, ""},
		{"", false, "", nil, ""},
	} {
		v, ok := Parse(c.tag)
		if ok != c.ok || (ok && (v.Prefix != c.prefix || !slices.Equal(v.Nums, c.nums) || v.Suffix != c.suffix || v.Tag != c.tag)) {
			t.Errorf("Parse(%q) = %+v, %v", c.tag, v, ok)
		}
	}
}

func TestPreReleasesAreTold(t *testing.T) {
	for tag, want := range map[string]bool{
		"2.0.0-rc1": true, "1.4.0-beta.2": true, "3.1-nightly": true, "1.0.0-alpha": true, "4.0-dev": true, "8.0.0-rc0-noble": true,
		"2.0.0": false, "16.16-alpine": false, "0.8.7-pg15-bookworm": false, "1.2.3-alpine3.20": false, "3.27.2-1": false,
	} {
		v, ok := Parse(tag)
		if !ok || v.PreRelease() != want {
			t.Errorf("%s: pre-release %v, want %v", tag, v.PreRelease(), want)
		}
	}
}

func p(t *testing.T, tag string) V {
	t.Helper()
	v, ok := Parse(tag)
	if !ok {
		t.Fatalf("%q is no version", tag)
	}
	return v
}

func TestRangesAllowWhatTheySay(t *testing.T) {
	for _, c := range []struct {
		cur, cand, rng string
		want           bool
	}{
		{"12.1.0", "12.1.2", Patch, true},
		{"12.1.0", "12.2.0", Patch, false},
		{"12.1.0", "12.2.0", Minor, true},
		{"12.1.0", "13.0.0", Minor, false},
		{"12.1.0", "12.1.0", Minor, false},
		{"12.1.2", "12.1.0", Minor, false},
		{"16.16", "16.17", Patch, false}, // two numbers: no patch level
		{"16.16", "16.17", Minor, true},
		{"16.16", "17.0", Minor, false},
		{"12.1.0", "12.1.2", None, false},
		{"12.1.0", "12.1.2", "", false},
		{"1.2.3.4", "1.2.3.5", Patch, true},
	} {
		if got := InRange(p(t, c.cur), p(t, c.cand), c.rng); got != c.want {
			t.Errorf("InRange(%s, %s, %q) = %v", c.cur, c.cand, c.rng, got)
		}
	}
	if Level(p(t, "8.0.20"), p(t, "9.0.1")) != LevelMajor || Level(p(t, "8.0.20"), p(t, "8.2.1")) != LevelMinor || Level(p(t, "8.0.20"), p(t, "8.0.21")) != LevelPatch {
		t.Error("levels")
	}
}

func tagsOf(vs []V) []string {
	var out []string
	for _, v := range vs {
		out = append(out, v.Tag)
	}
	return out
}

func TestNewerStaysInTheSchemeAndSkipsPreReleases(t *testing.T) {
	rel := Releases([]string{"16.15-alpine", "16.16-alpine", "16.17-alpine", "17.2-alpine", "16.17", "16.18-rc1-alpine", "16-alpine", "latest", "16.17-alpine3.21"})
	got := tagsOf(Newer(p(t, "16.16-alpine"), rel))
	if !slices.Equal(got, []string{"17.2-alpine", "16.17-alpine"}) {
		t.Errorf("newer: %v", got)
	}
	best, ok := Best(p(t, "16.16-alpine"), Newer(p(t, "16.16-alpine"), rel), Minor)
	if !ok || best.Tag != "16.17-alpine" {
		t.Errorf("best in minor: %v %v", best, ok)
	}
	if _, ok := Best(p(t, "16.16-alpine"), Newer(p(t, "16.16-alpine"), rel), Patch); ok {
		t.Error("nothing in patch for a two-number version")
	}
}

func TestMovingTagsAndTheirFamilies(t *testing.T) {
	rel := Releases([]string{"v3", "v3.4", "v3.4.1", "v3.4.2", "v4.0.0", "v3.5.0-rc1", "commit-abc", "latest", "8.2.1", "8.2", "8", "8.2.1-noble", "9.0.0"})
	if !Moving("v3", rel) || !Moving("latest", rel) || !Moving("8", rel) || Moving("v3.4.2", rel) || Moving("8.2.1", rel) {
		t.Error("moving")
	}
	if got := tagsOf(Family("v3", rel)); !slices.Equal(got, []string{"v3.4.2", "v3.4.1"}) {
		t.Errorf("family of v3: %v", got)
	}
	if got := tagsOf(Family("latest", rel)); !slices.Equal(got, []string{"9.0.0", "8.2.1", "v4.0.0", "v3.4.2", "v3.4.1"}) {
		t.Errorf("family of latest: %v", got)
	}
}

// Two dated builds (a date and a commit) are compared by date, and nothing else is by a suffix that differs.
func TestDatedBuildsAreOneScheme(t *testing.T) {
	cur := p(t, "2026.12.16-8394d4f5b")
	got := tagsOf(Newer(cur, Releases([]string{"2026.12.26-0a1b2c3d4", "2026.12.10-aaaaaaa", "2026.12.27", "2026.12.28-arm64", "latest"})))
	if strings.Join(got, " ") != "2026.12.26-0a1b2c3d4" {
		t.Errorf("newer: %v", got)
	}
	if p(t, "16.17-abcdef0").SameScheme(p(t, "16.17-abcdef1")) {
		t.Error("two suffixes that differ are one scheme without a date")
	}
}
