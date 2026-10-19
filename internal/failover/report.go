// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"bufio"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Decision is one step of the policy that both the bash watcher and the shadow log, in the same words (core.sh's log lines, kept by this port).
type Decision string

const (
	DecDown        Decision = "down"         // "<home> down by all 3 checks"
	DecAskPromote  Decision = "ask-promote"  // "asked the owner (promote request ...)"
	DecAskFailback Decision = "ask-failback" // "asked the owner (failback request ...)"
	DecPromote     Decision = "promote"      // "down N min: promoting (...)"
	DecRecovered   Decision = "recovered"    // "<home> recovered before promotion"
	DecHomeUp      Decision = "home-up"      // "<home> answers again; asking about failback"
	DecHomeDown    Decision = "home-down"    // "<home> went down again before failback"
	DecFailback    Decision = "failback"     // "healthy N min: failing back (...)"
	DecReject      Decision = "reject"       // "owner rejected ... request"
)

var decisions = []struct {
	re  *regexp.Regexp
	dec Decision
}{
	{regexp.MustCompile(`down by all 3 checks`), DecDown},
	{regexp.MustCompile(`^asked the owner \(promote request`), DecAskPromote},
	{regexp.MustCompile(`^asked the owner \(failback request`), DecAskFailback},
	{regexp.MustCompile(`^down \d+ min: promoting`), DecPromote},
	{regexp.MustCompile(`recovered before promotion`), DecRecovered},
	{regexp.MustCompile(`answers again; asking about failback`), DecHomeUp},
	{regexp.MustCompile(`went down again before failback`), DecHomeDown},
	{regexp.MustCompile(`^healthy \d+ min: failing back`), DecFailback},
	{regexp.MustCompile(`^owner rejected`), DecReject},
}

// Classify says which decision a log line is; resends, notices and the scripts' own steps are none.
func Classify(msg string) (Decision, bool) {
	for _, d := range decisions {
		if d.re.MatchString(msg) {
			return d.dec, true
		}
	}
	return "", false
}

// Entry is one decision in a log.
type Entry struct {
	At       time.Time
	Decision Decision
	Text     string
}

// allowed says the owner allowed it (the shadow never hears answers).
func (e Entry) allowed() bool { return strings.Contains(e.Text, "(you allowed it)") }

// ParseBashLog reads a watcher's rev.log ("<RFC 3339 time> <message>" lines; the scripts' other output is skipped) from since on.
func ParseBashLog(r io.Reader, since time.Time) []Entry {
	var out []Entry
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		at, msg, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339, at)
		if err != nil || t.Before(since) {
			continue
		}
		if d, ok := Classify(msg); ok {
			out = append(out, Entry{At: t.UTC(), Decision: d, Text: msg})
		}
	}
	return out
}

// Pair is a decision both made.
type Pair struct {
	Bash, Shadow Entry
	// Expected is set when they differ only because of an answer the shadow cannot hear: the owner allowed (the bash acted at once, the shadow
	// after the approval time) or rejected (the bash holds, the shadow acts on silence).
	Expected string
}

// Comparison is the bash watcher's decisions against the shadow's.
type Comparison struct {
	Matched    []Pair
	OnlyBash   []Entry
	OnlyShadow []Entry
}

// Agree is the gate of M4c: every decision has its match (exactly, or differing only by an answer the shadow could not hear).
func (c Comparison) Agree() bool { return len(c.OnlyBash) == 0 && len(c.OnlyShadow) == 0 }

// Compare pairs the decisions of the two logs: the same decision within tolerance (the cron minute against Hermes's), or, for a promotion or a
// failback the owner answered, within the approval time after it. A Reject is the owner's, so it is only in the bash log; the shadow's action on
// silence that follows it is expected.
func Compare(bash, shadow []Entry, tolerance, approve time.Duration) Comparison {
	sort.SliceStable(bash, func(i, j int) bool { return bash[i].At.Before(bash[j].At) })
	sort.SliceStable(shadow, func(i, j int) bool { return shadow[i].At.Before(shadow[j].At) })
	used := make([]bool, len(shadow))
	var c Comparison
	within := func(d, lo, hi time.Duration) bool { return d >= lo && d <= hi }
	rejectedBefore := func(e Entry) bool { // a Reject in the bash log since the request this action answers
		for i := len(bash) - 1; i >= 0; i-- {
			b := bash[i]
			if b.At.After(e.At) {
				continue
			}
			switch b.Decision {
			case DecReject:
				return true
			case DecAskPromote, DecAskFailback, DecPromote, DecFailback:
				return false // an earlier episode
			}
		}
		return false
	}
	for _, b := range bash {
		if b.Decision == DecReject {
			continue
		}
		found := -1
		expected := ""
		for i, s := range shadow {
			if used[i] || s.Decision != b.Decision {
				continue
			}
			d := s.At.Sub(b.At)
			if within(d, -tolerance, tolerance) {
				found = i
				break
			}
			if (b.Decision == DecPromote || b.Decision == DecFailback) && b.allowed() && within(d, 0, approve+tolerance) {
				found, expected = i, "the owner allowed it on the bash request; the shadow hears no answers and acted on silence"
				break
			}
		}
		if found < 0 {
			c.OnlyBash = append(c.OnlyBash, b)
			continue
		}
		used[found] = true
		c.Matched = append(c.Matched, Pair{Bash: b, Shadow: shadow[found], Expected: expected})
	}
	for i, s := range shadow {
		if used[i] {
			continue
		}
		if (s.Decision == DecPromote || s.Decision == DecFailback) && rejectedBefore(s) {
			c.Matched = append(c.Matched, Pair{Shadow: s, Expected: "the owner rejected the bash request; the shadow hears no answers and acted on silence"})
			continue
		}
		c.OnlyShadow = append(c.OnlyShadow, s)
	}
	sort.SliceStable(c.Matched, func(i, j int) bool { return c.Matched[i].Shadow.At.Before(c.Matched[j].Shadow.At) })
	return c
}
