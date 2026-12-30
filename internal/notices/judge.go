// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notices

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Provider is how one provider's feed is read.
type Provider struct {
	ID, Name string
	// Match is which titles are about maintenance, Ignore which of those are not about a server (nil: none).
	Match, Ignore *regexp.Regexp
	// Node finds the names of the provider's machines in a text (nil: it names none), and Locations its data centres.
	Node      *regexp.Regexp
	Locations map[string]*regexp.Regexp
}

// Host is one of our servers at a provider. Node, the provider's name for the machine it runs on, may be unknown.
type Host struct {
	Name, Location, Node string
}

// quiet is how long after its last sign of life (its end, its start or its last update) a notice nobody closed still counts as current.
const quiet = 48 * time.Hour

// soon is how near the start of the work has to be for a warning.
const soon = time.Hour

// Notice is one maintenance, from every entry that tells of it.
type Notice struct {
	Provider string
	IDs      []string // its entries, newest first
	Title    string
	Link     string
	Text     string
	Updates  []string
	Updated  time.Time
	Hosts    []string // ours that it can touch, sorted
	// Unsure is why it is taken to touch them when it names no machine of ours.
	Unsure     string
	Start, End time.Time // zero: not found in the text
	Finished   bool
	// Marks are what makes it worth telling again when one is added: the times it names, the updates that change the plan and the hosts.
	Marks []string
}

// Judge picks the notices that can touch one of the hosts, newest first. Entries that say the same (Contabo publishes some twice) are one notice.
func Judge(p Provider, hosts []Host, entries []Entry) []Notice {
	var out []Notice
	at := map[string]int{}
	for _, e := range entries {
		if !p.Match.MatchString(e.Title) || p.Ignore != nil && p.Ignore.MatchString(e.Title) {
			continue
		}
		key := e.Title + "\n" + e.Text
		if i, ok := at[key]; ok {
			n := &out[i]
			n.IDs = append(n.IDs, e.ID)
			for _, u := range e.Updates {
				if !slices.Contains(n.Updates, u) {
					n.Updates = append(n.Updates, u)
				}
			}
			if e.Updated.After(n.Updated) {
				n.Updated = e.Updated
			}
			continue
		}
		at[key] = len(out)
		out = append(out, Notice{Provider: p.ID, IDs: []string{e.ID}, Title: e.Title, Link: e.Link, Text: e.Text, Updates: e.Updates, Updated: e.Updated})
	}
	kept := out[:0]
	for _, n := range out {
		all := strings.Join(append([]string{n.Title, n.Text}, n.Updates...), "\n")
		if n.Hosts, n.Unsure = touched(p, hosts, all); len(n.Hosts) == 0 {
			continue
		}
		n.Start, n.End = window(n.Title+"\n"+n.Text, n.Updated)
		n.Finished = finished(n)
		n.Marks = marks(n)
		kept = append(kept, n)
	}
	return kept
}

// touched is which hosts a text can be about. A host whose node is known is matched by it when the text names any; otherwise by its location when the text names
// any; and a text that names neither is about every host at the provider. Where it is not certain, a notice too many is better than one missed.
func touched(p Provider, hosts []Host, text string) (names []string, unsure string) {
	nodes := map[string]bool{}
	if p.Node != nil {
		for _, n := range p.Node.FindAllString(text, -1) {
			nodes[strings.ToUpper(n)] = true
		}
	}
	places := map[string]bool{}
	for l, re := range p.Locations {
		if re.MatchString(text) {
			places[l] = true
		}
	}
	for _, h := range hosts {
		switch {
		case len(nodes) > 0 && h.Node != "":
			if nodes[strings.ToUpper(h.Node)] {
				names = append(names, h.Name)
			}
		case len(places) > 0 && h.Location != "":
			if places[h.Location] {
				names = append(names, h.Name)
				if len(nodes) > 0 {
					unsure = "It names machines, and which one this server is on is not in the manifest."
				}
			}
		default:
			names = append(names, h.Name)
			unsure = "It names no location, so it may be about any server there."
		}
	}
	slices.Sort(names)
	return names, unsure
}

var (
	doneRE = regexp.MustCompile(`(?i)\b(?:is|are|was|were|has|have|been|now|successfully|fully) (?:been |now |fully |all |successfully )*(?:complete|completed|resolved|restored|finished|concluded|back online|online)\b|^services restored\b|\bmaintenance (?:complete|completed|finished)\b|\bthis concludes\b`)
	// What takes a sentence's word for it back: "will not be completed today", "all nodes are online except ...", "once it is complete".
	notDoneRE = regexp.MustCompile(`(?i)\b(?:not|except|exception|once|until|when|if|after|before|will|some|most|partially|remaining work|no longer)\b|n't\b`)
	doneAsRE  = regexp.MustCompile(`(?i)^as this (?:scheduled |emergency )?maintenance is (?:now )?completed?\b`)
	changeRE  = regexp.MustCompile(`(?i)\b(?:longer than|extend(?:ed|ing)?|postponed?|resched\w+|delay(?:ed)?|cancell?ed|new (?:time|date|window|start)|moved to|will (?:now )?(?:start|begin|resume|continue)|tomorrow)\b`)
	sentences = regexp.MustCompile(`[.!?](?:\s+|$)|\n+`)
	clockRE   = regexp.MustCompile(`(?i)\b\d{1,2}:\d\d(?: ?[ap]m)?\b|\b\d{1,2} ?[ap]m\b`)
)

// filedDoneRE is Contabo's name for what is over ("Finished Maintenances: UK 1 Data Center").
var (
	filedDoneRE = regexp.MustCompile(`(?i)^finished\b`)
	emergencyRE = regexp.MustCompile(`(?i)\bemergency\b`)
)

func saysDone(update string) bool {
	for _, s := range sentences.Split(update, -1) {
		if doneAsRE.MatchString(s) || doneRE.MatchString(s) && !notDoneRE.MatchString(s) {
			return true
		}
	}
	return false
}

// finished says whether the work is over: the feed files it so, or the last update that says anything about its course says so. An update that ends one part and
// moves the rest is no end.
func finished(n Notice) bool {
	if filedDoneRE.MatchString(n.Title) {
		return true
	}
	done := false
	for _, u := range n.Updates {
		if changeRE.MatchString(u) && !saysDone(u) {
			done = false
		} else if saysDone(u) {
			done = true
		}
	}
	return done
}

func marks(n Notice) []string {
	set := map[string]bool{}
	for _, c := range clockRE.FindAllString(n.Title+"\n"+n.Text, -1) {
		set["time:"+strings.ToLower(strings.ReplaceAll(c, " ", ""))] = true
	}
	if m := dateRE.FindString(n.Title + "\n" + n.Text); m != "" {
		set["date:"+strings.ToLower(m)] = true
	}
	for _, u := range n.Updates {
		if changeRE.MatchString(u) {
			sum := sha256.Sum256([]byte(u))
			set["update:"+hex.EncodeToString(sum[:6])] = true
		}
	}
	for _, h := range n.Hosts {
		set["host:"+h] = true
	}
	return slices.Sorted(maps.Keys(set))
}

// Until is when a notice nobody closes stops counting as current.
func (n Notice) Until() time.Time {
	last := n.Updated
	for _, t := range []time.Time{n.Start, n.End} {
		if t.After(last) {
			last = t
		}
	}
	return last.Add(quiet)
}

// Current says whether the work is still ahead or going on.
func (n Notice) Current(now time.Time) bool { return !n.Finished && now.Before(n.Until()) }

var urgentRE = regexp.MustCompile(`(?i)\b(?:emergency|shortly|about to (?:commence|start|begin)|(?:currently|now) (?:undergoing|performing|proceeding|offline)|in progress|proceeding with .{0,40}\bnow)\b`)

// Urgent says whether the work starts within the hour, has begun, or is an emergency.
func (n Notice) Urgent(now time.Time) bool {
	if n.Finished {
		return false
	}
	if !n.Start.IsZero() && !n.Start.After(now.Add(soon)) {
		return true
	}
	// "shortly" says nothing about now when the notice also gives a start that is far off
	return n.Start.IsZero() && urgentRE.MatchString(strings.Join(append([]string{n.Title, n.Text}, n.Updates...), "\n")) ||
		emergencyRE.MatchString(n.Title)
}

const (
	monthNames = `January|February|March|April|May|June|July|August|September|October|November|December`
	clock      = `(\d{1,2}):(\d\d)(?: ?([AaPp][Mm]))?`
	zoneNames  = `UTC|GMT|CEST|CET|Pacific(?: Time)?|P[SD]?T|Eastern(?: Time)?|E[SD]?T|Central(?: Time)?|C[SD]?T`
)

var (
	dateRE   = regexp.MustCompile(`\b(?:(` + monthNames + `) (\d{1,2})|(\d{1,2}) (` + monthNames + `))(?:st|nd|rd|th)?(?:,? (20\d\d))?\b`)
	windowRE = regexp.MustCompile(clock + `(?: ?(` + zoneNames + `)\b)?(?: ?(?:to|until|till|and|-|–|—) ?` + clock + `(?: ?(` + zoneNames + `)\b)?)?`)
)

// zone knows the zones the feeds write. "CST" and the like are taken as the place's time, whichever half of the year it is, as people mean them.
func zone(name string) *time.Location {
	var loc *time.Location
	var err error
	switch u := strings.ToUpper(name); {
	case u == "UTC" || u == "GMT":
		return time.UTC
	case u == "CET":
		return time.FixedZone("CET", 3600)
	case u == "CEST":
		return time.FixedZone("CEST", 7200)
	case strings.HasPrefix(u, "P"):
		loc, err = time.LoadLocation("America/Los_Angeles")
	case strings.HasPrefix(u, "E"):
		loc, err = time.LoadLocation("America/New_York")
	case strings.HasPrefix(u, "C"):
		loc, err = time.LoadLocation("America/Chicago")
	default:
		return nil
	}
	if err != nil {
		return nil
	}
	return loc
}

// window finds when the work is: the first clock time with a zone, on the first date the text names, else on the day it was written. What it cannot read it leaves
// out; the message carries the text itself anyway.
func window(text string, written time.Time) (start, end time.Time) {
	for _, m := range windowRE.FindAllStringSubmatch(text, -1) {
		z := m[4]
		if z == "" {
			z = m[8]
		}
		loc := zone(z)
		if loc == nil {
			continue
		}
		y, mo, d := written.In(loc).Date()
		if dm := dateRE.FindStringSubmatch(text); dm != nil {
			name, day := dm[1], dm[2]
			if name == "" {
				name, day = dm[4], dm[3]
			}
			t, err := time.Parse("January 2", name+" "+day)
			if err != nil {
				continue
			}
			mo, d = t.Month(), t.Day()
			if dm[5] != "" {
				fmt.Sscan(dm[5], &y)
			} else if t := time.Date(y, mo, d, 0, 0, 0, 0, loc); written.Sub(t) > 180*24*time.Hour {
				y++ // written in December about January
			}
		}
		h, mi, ok := hour(m[1], m[2], m[3], m[7])
		if !ok {
			continue
		}
		start = time.Date(y, mo, d, h, mi, 0, 0, loc)
		if m[5] != "" {
			if h, mi, ok := hour(m[5], m[6], m[7], ""); ok {
				end = time.Date(y, mo, d, h, mi, 0, 0, loc)
				if end.Before(start) {
					end = end.AddDate(0, 0, 1)
				}
			}
		}
		return start, end
	}
	return start, end
}

// hour reads a clock time. "11:00 to 11:30 PM" gives the half of the day once: other is the second time's.
func hour(h, m, half, other string) (hh, mm int, ok bool) {
	fmt.Sscan(h, &hh)
	fmt.Sscan(strings.TrimPrefix(m, "0"), &mm)
	if half == "" {
		half = other
	}
	switch strings.ToLower(half) {
	case "am":
		hh %= 12
	case "pm":
		hh = hh%12 + 12
	}
	return hh, mm, hh < 24 && mm < 60
}
