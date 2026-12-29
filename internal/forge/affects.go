// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package forge

import (
	"regexp"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/imagever"
)

// Verdict is whether an advisory covers a version.
type Verdict int

const (
	No      Verdict = iota
	Yes             // the version is in one of its ranges
	Unclear         // a range could not be read ("current dev"), and none that could covers it
)

// Affects says whether the advisory covers cur, and the version its author says fixes it ("" when not said). Only cur's numbers count: a suffix
// of our own (-longurl, -alpine) is not part of the project's version.
func (a Advisory) Affects(cur imagever.V) (Verdict, string) {
	out := No
	for _, v := range a.Vulns {
		var fixes []imagever.V
		for _, o := range a.Vulns { // a package's release lines are sometimes listed one by one, each with its own fix
			if o.Package == v.Package {
				fixes = append(fixes, fixesOf(o.Patched)...)
			}
		}
		switch in(v, fixes, cur) {
		case Yes:
			p := strings.TrimSpace(v.Patched)
			if p == "null" || p == "none" {
				p = ""
			}
			return Yes, p
		case Unclear:
			out = Unclear
		}
	}
	if len(a.Vulns) == 0 {
		out = Unclear
	}
	return out, ""
}

var (
	versionPat   = `v?\.?\d+(?:\.\d+)*(?:-[0-9A-Za-z.]+)?`
	constraintRE = regexp.MustCompile(`^(>=|=>|<=|=<|==|=|<|>)\s*(` + versionPat + `)$`)
	spanRE       = regexp.MustCompile(`^(` + versionPat + `)(?:\s+-\s+|\s+through\s+|\s+to\s+)(` + versionPat + `)$`)
	tightSpanRE  = regexp.MustCompile(`^(v?\d+(?:\.\d+)+)-(v?\d+(?:\.\d+)+)$`)
	belowRE      = regexp.MustCompile(`^(` + versionPat + `) and (?:below|earlier|older)$`)
	lineRE       = regexp.MustCompile(`^(v?\d+(?:\.\d+)*)\.[xX*]$`)
	fixRE        = regexp.MustCompile(versionPat)
	// "none released (only main between #40431 and #41226)": the bug was fixed before any release had it
	noReleaseRE = regexp.MustCompile(`(?i)^none released(?:\s*\([^)]*\))?$`)
)

func parse(s string) (imagever.V, bool) {
	return imagever.Parse(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "v."), "v"))
}

func fixesOf(patched string) []imagever.V {
	var out []imagever.V
	for _, p := range strings.Split(patched, ",") {
		if v, ok := parse(fixRE.FindString(p)); ok && !strings.Contains(p, "@") {
			out = append(out, v)
		}
	}
	return out
}

// span is a range of versions; a nil end is open.
type span struct {
	lo, hi       *imagever.V
	loOut, hiOut bool // the end itself is not in it
}

func (s span) has(cur imagever.V) bool {
	if s.lo != nil {
		if c := compare(cur, *s.lo); c < 0 || (c == 0 && s.loOut) {
			return false
		}
	}
	if s.hi != nil {
		if c := compare(cur, *s.hi); c > 0 || (c == 0 && s.hiOut) {
			return false
		}
	}
	return true
}

// in judges one range as its author wrote it by hand. Several upper bounds are one per release line ("<= 9.1.1, <= 9.0.5, <= 8.1.9") or the same one
// twice ("<= 0.8.7, < 0.8.8"), so the highest counts, and the fix of cur's own line decides. A version named alone is the one the author tried: the
// range goes on until the fix. A range that says no release has the bug covers none. Other text that cannot be read is judged by the fix alone.
func in(v Vuln, fixes []imagever.V, cur imagever.V) Verdict {
	if fixed(cur, fixes) || noReleaseRE.MatchString(strings.TrimSpace(v.Range)) {
		return No
	}
	var spans []span
	var bounds span
	var exact []imagever.V
	constraints := false
	for _, p := range strings.Split(strings.NewReplacer("≤", "<=", "≥", ">=").Replace(v.Range), ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		op, ver, hi := "", "", ""
		if m := constraintRE.FindStringSubmatch(p); m != nil {
			op, ver = m[1], m[2]
		} else if m := belowRE.FindStringSubmatch(p); m != nil {
			op, ver = "<=", m[1]
		} else if m := tightSpanRE.FindStringSubmatch(p); m != nil {
			ver, hi = m[1], m[2]
		} else if m := spanRE.FindStringSubmatch(p); m != nil {
			ver, hi = m[1], m[2]
		} else if m := lineRE.FindStringSubmatch(p); m != nil {
			w, ok := parse(m[1])
			if !ok {
				return older(cur, fixes)
			}
			next := imagever.V{Nums: append([]int(nil), w.Nums...)}
			next.Nums[len(next.Nums)-1]++
			spans = append(spans, span{lo: &w, hi: &next, hiOut: true})
			continue
		} else {
			ver = p
		}
		w, ok := parse(ver)
		if !ok {
			return older(cur, fixes)
		}
		if hi != "" {
			h, ok := parse(hi)
			if !ok {
				return older(cur, fixes)
			}
			spans = append(spans, span{lo: &w, hi: &h})
			continue
		}
		switch op {
		case "", "=", "==":
			exact = append(exact, w)
		case ">", ">=", "=>":
			constraints = true
			if bounds.lo == nil || compare(w, *bounds.lo) < 0 {
				bounds.lo, bounds.loOut = &w, op == ">"
			}
		default:
			constraints = true
			if c := 1; bounds.hi != nil {
				if c = compare(w, *bounds.hi); c < 0 || (c == 0 && op == "<") {
					continue
				}
			}
			bounds.hi, bounds.hiOut = &w, op == "<"
		}
	}
	if !constraints && len(exact) == 0 && len(spans) == 0 {
		return older(cur, fixes)
	}
	for i := range exact {
		e := span{lo: &exact[i], hi: &exact[i]}
		switch {
		case constraints && bounds.hi != nil:
			e.hi, e.hiOut = bounds.hi, bounds.hiOut
		case len(fixes) > 0:
			e.hi = nil // cur is not fixed
		}
		spans = append(spans, e)
	}
	if constraints && (len(exact) == 0 || bounds.lo != nil) {
		spans = append(spans, bounds)
	}
	for _, s := range spans {
		if s.has(cur) {
			return Yes
		}
	}
	return No
}

// fixed says whether cur has the fix: it is at or after the fix of its own release line (the same major and minor), or, when none is named for that
// line, at or after the highest fix. A fix given as a line only (">= v3.7") says nothing about the releases of that line.
func fixed(cur imagever.V, fixes []imagever.V) bool {
	c := pad(cur.Nums)
	best := -1
	own, has := false, false
	for i, f := range fixes {
		n := pad(f.Nums)
		if n[0] == c[0] && n[1] == c[1] {
			own = true
			has = has || (len(f.Nums) > 2 || len(cur.Nums) <= 2) && compare(cur, f) >= 0
		}
		if best < 0 || compare(f, fixes[best]) > 0 {
			best = i
		}
	}
	if own {
		return has
	}
	return best >= 0 && compare(cur, fixes[best]) >= 0
}

// older judges by the fix alone: cur does not have it, so it is covered when a release line is not all that is known of the fix.
func older(cur imagever.V, fixes []imagever.V) Verdict {
	for _, f := range fixes {
		if compare(cur, f) < 0 {
			return Yes
		}
	}
	return Unclear
}

// compare orders cur, a release, against a version of an advisory; a release is newer than the pre-releases of the same numbers.
func compare(cur, w imagever.V) int {
	c := imagever.Compare(imagever.V{Nums: pad(cur.Nums)}, imagever.V{Nums: pad(w.Nums)})
	if c == 0 && w.PreRelease() {
		return 1
	}
	return c
}

func pad(n []int) []int {
	out := make([]int, 4)
	copy(out, n)
	return out
}

var securityRE = regexp.MustCompile(`(?im)\bsecurity[- ](?:fix|release|update|patch|related|vulnerab|issue)|\bCVE-\d{4}-\d+|\bGHSA-[0-9a-z]{4}-|^#+ .*\bsecurity\b|\bvulnerabilit`)

// MentionsSecurity says whether the release's notes speak of security fixes. A hint, not a verdict: some projects publish no advisories, and some
// only later.
func (r Release) MentionsSecurity() bool { return securityRE.MatchString(r.Body) }
