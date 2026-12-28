// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package imagever reads versions out of image tags, so that an update can pick a newer tag inside a range (hermes #277; docs/rollout/failover.md, "Newer
// versions"). A tag is a version when it is numbers joined by dots, optionally after a "v" and before a suffix that starts with "-" or "_":
// 12.1.0, v2.37.2, 16.16-alpine, 0.8.7-pg15-bookworm. Two tags are compared only within one scheme (the same prefix, as many numbers and the same
// suffix): 16.17-alpine is a newer 16.16-alpine, 16.17 and 17-alpine are not. The image's own version label is not trusted for this (mongo's
// says 24.04, its Ubuntu base; mollysocket's says nightly).
package imagever

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Ranges of the manifest's update field.
const (
	Patch = "patch" // newer versions with the same major and minor
	Minor = "minor" // newer versions with the same major
	None  = "none"  // updated by hand: nothing is applied, newer versions are reported
)

// Levels: how far a newer version is from the current one.
const (
	LevelPatch = "patch"
	LevelMinor = "minor"
	LevelMajor = "major"
)

// V is a tag read as a version.
type V struct {
	Tag    string
	Prefix string // "v" or ""
	Nums   []int  // one to four numbers: major, minor, patch, ...
	Suffix string // "" or what follows the numbers, from its "-" or "_"
}

var tagRE = regexp.MustCompile(`^([vV]?)(\d+(?:\.\d+){0,3})((?:[-_].*)?)$`)

// Parse reads a tag as a version; ok is false for a tag that is not one (latest, stable, nightly, sha-1234abc).
func Parse(tag string) (V, bool) {
	m := tagRE.FindStringSubmatch(tag)
	if m == nil {
		return V{}, false
	}
	v := V{Tag: tag, Prefix: m[1], Suffix: m[3]}
	for _, f := range strings.Split(m[2], ".") {
		n, err := strconv.Atoi(f)
		if err != nil || len(f) > 9 {
			return V{}, false
		}
		v.Nums = append(v.Nums, n)
	}
	return v, true
}

var preRE = regexp.MustCompile(`^(alpha|beta|rc|pre|preview|dev|devel|nightly|snapshot|canary|edge|next|unstable|experimental|test|a|b)\d*$`)

// PreRelease says whether the suffix marks a pre-release or a development build (2.0-rc1, 1.4.0-beta.2, 3.1-nightly): never a candidate.
func (v V) PreRelease() bool {
	for _, f := range strings.FieldsFunc(strings.ToLower(v.Suffix), func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == '+' }) {
		if preRE.MatchString(f) {
			return true
		}
	}
	return false
}

// SameScheme says whether two versions can be compared: the same prefix, as many numbers and the same suffix. The suffixes of two dated builds are
// their commits, so they always differ.
func (v V) SameScheme(w V) bool {
	return v.Prefix == w.Prefix && len(v.Nums) == len(w.Nums) && (v.Suffix == w.Suffix || (v.dated() && w.dated()))
}

var commitRE = regexp.MustCompile(`^-[0-9a-f]{7,40}$`)

// dated says whether the version is a date and a commit (searxng's 2026.12.16-8394d4f5b).
func (v V) dated() bool {
	return len(v.Nums) == 3 && v.Nums[0] >= 2000 && v.Nums[0] < 2100 && v.Nums[1] >= 1 && v.Nums[1] <= 12 && v.Nums[2] >= 1 && v.Nums[2] <= 31 &&
		commitRE.MatchString(v.Suffix)
}

// Extends says whether v is a more precise version of base, in base's family: v3.4.1 of v3, 16.17-alpine of 16-alpine.
func (v V) Extends(base V) bool {
	if v.Prefix != base.Prefix || v.Suffix != base.Suffix || len(v.Nums) <= len(base.Nums) {
		return false
	}
	for i, n := range base.Nums {
		if v.Nums[i] != n {
			return false
		}
	}
	return true
}

// Compare orders two versions by their numbers (a missing number counts as 0; on a tie the more precise one is the greater).
func Compare(a, b V) int {
	for i := 0; i < max(len(a.Nums), len(b.Nums)); i++ {
		x, y := at(a.Nums, i), at(b.Nums, i)
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a.Nums) < len(b.Nums):
		return -1
	case len(a.Nums) > len(b.Nums):
		return 1
	}
	return 0
}

func at(n []int, i int) int {
	if i < len(n) {
		return n[i]
	}
	return 0
}

// Level is how far cand is from cur: major when the first number differs, minor the second, patch any later one.
func Level(cur, cand V) string {
	for i := 0; i < max(len(cur.Nums), len(cand.Nums)); i++ {
		if at(cur.Nums, i) != at(cand.Nums, i) {
			switch i {
			case 0:
				return LevelMajor
			case 1:
				return LevelMinor
			}
			return LevelPatch
		}
	}
	return LevelPatch
}

// InRange says whether the range allows cand as an update of cur: newer, and at most a patch (the same major and minor) or a minor (the same
// major) away. A two-number version (postgres 16.16) has no patch level: patch allows nothing newer, minor allows 16.17. None allows nothing.
func InRange(cur, cand V, rng string) bool {
	if Compare(cand, cur) <= 0 {
		return false
	}
	switch l := Level(cur, cand); rng {
	case Patch:
		return l == LevelPatch
	case Minor:
		return l != LevelMajor
	}
	return false
}

// Releases are the tags that are versions and not pre-releases, newest first.
func Releases(tags []string) []V {
	var out []V
	for _, t := range tags {
		if v, ok := Parse(t); ok && !v.PreRelease() {
			out = append(out, v)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return Compare(out[i], out[j]) > 0 })
	return out
}

// Newer are the releases of cur's scheme that are newer than cur, newest first.
func Newer(cur V, releases []V) []V {
	var out []V
	for _, r := range releases {
		if r.SameScheme(cur) && Compare(r, cur) > 0 {
			out = append(out, r)
		}
	}
	return out
}

// Family are the releases a moving tag can point at, newest first: for a version tag (v3, 16-alpine) the most precise releases that extend it,
// for any other tag (latest, stable, a bare name) the most precise releases without a suffix. Each is a full version a person would pin.
func Family(tag string, releases []V) []V {
	base, isVersion := Parse(tag)
	var cands []V
	for _, r := range releases {
		switch {
		case isVersion && r.Extends(base):
			cands = append(cands, r)
		case !isVersion && r.Suffix == "":
			cands = append(cands, r)
		}
	}
	most := 0
	for _, r := range cands {
		most = max(most, len(r.Nums))
	}
	var out []V
	for _, r := range cands {
		if len(r.Nums) == most {
			out = append(out, r)
		}
	}
	return out
}

// Moving says whether a tag follows releases rather than naming one: latest, a bare name, a non-version tag, or a version tag that more precise
// releases extend (v3 while v3.4.1 exists, postgres 16 while 16.16 exists).
func Moving(tag string, releases []V) bool {
	v, ok := Parse(tag)
	if !ok {
		return true
	}
	for _, r := range releases {
		if r.Extends(v) {
			return true
		}
	}
	return false
}

// Best is the newest of newer (newest first) that the range allows as an update of cur; ok is false when there is none.
func Best(cur V, newer []V, rng string) (V, bool) {
	for _, n := range newer {
		if InRange(cur, n, rng) {
			return n, true
		}
	}
	return V{}, false
}
