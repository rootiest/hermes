// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package notices reads the maintenance notices of the hosting providers and judges them: which of the manifest's hosts one can touch, when the work
// is, whether it is over, and whether it changed enough to tell again (docs/provider-notices.md).
//
// A notice is text from outside. It is shown as plain text and never acted on.
package notices

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"
)

// maxEntries is how many of a feed's entries are read, newest first: RackNerd's holds every one since 2020.
const maxEntries = 200

// Entry is one entry of a feed, as text.
type Entry struct {
	ID       string
	Title    string
	Link     string
	Category string
	Updated  time.Time
	Text     string   // the notice as first written
	Updates  []string // what was added to it since, each once
	Mail     bool     // it came by email, and will not change
}

type atomFeed struct {
	XMLName xml.Name    `xml:"feed"`
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID       string     `xml:"id"`
	Title    atomText   `xml:"title"`
	Updated  string     `xml:"updated"`
	Summary  atomText   `xml:"summary"`
	Content  atomText   `xml:"content"`
	Links    []atomLink `xml:"link"`
	Category []struct {
		Term string `xml:"term,attr"`
	} `xml:"category"`
}

type atomLink struct {
	Rel  string `xml:"rel,attr"`
	Href string `xml:"href,attr"`
}

// atomText is a text of Atom: plain, HTML written as text, or XHTML elements.
type atomText struct {
	Type  string `xml:"type,attr"`
	Chars string `xml:",chardata"`
	Inner string `xml:",innerxml"`
}

func (t atomText) text() string {
	if t.Type == "xhtml" {
		return plain(t.Inner)
	}
	return plain(t.Chars)
}

// Parse reads an Atom feed. A bare "&" is repaired, since Contabo's titles hold one ("VPS & VDS"). Anything else that is not a whole feed is an error, and so
// is a feed with no entries: both providers keep their old ones, so an empty answer is a broken one and must not pass for "no maintenance".
func Parse(b []byte) ([]Entry, error) {
	b, err := firstEntries(b, maxEntries)
	if err != nil {
		return nil, err
	}
	var f atomFeed
	if err := xml.Unmarshal(escapeBareAmps(b), &f); err != nil {
		return nil, fmt.Errorf("not a readable feed: %w", err)
	}
	if len(f.Entries) == 0 {
		return nil, errors.New("the feed has no entries")
	}
	out := make([]Entry, 0, len(f.Entries))
	for _, a := range f.Entries {
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(a.Updated))
		if err != nil {
			return nil, fmt.Errorf("entry %q: updated: %w", strings.TrimSpace(a.ID), err)
		}
		e := Entry{ID: strings.TrimSpace(a.ID), Title: oneLine(a.Title.text()), Updated: at}
		if e.ID == "" || e.Title == "" {
			return nil, errors.New("an entry has no id or no title")
		}
		for _, l := range a.Links {
			if (l.Rel == "" || l.Rel == "alternate") && strings.HasPrefix(l.Href, "https://") {
				e.Link = l.Href
				break
			}
		}
		var cats []string
		for _, c := range a.Category {
			cats = append(cats, c.Term)
		}
		e.Category = oneLine(strings.Join(cats, ", "))
		body := a.Summary.text()
		if body == "" {
			body = a.Content.text()
		}
		e.Text, e.Updates = splitUpdates(body)
		out = append(out, e)
	}
	return out, nil
}

// firstEntries cuts a feed after its first n entries, so that a long history costs no memory. The end of the feed must be there: an answer cut off on the way is not a feed.
func firstEntries(b []byte, n int) ([]byte, error) {
	const closeEntry, closeFeed = "</entry>", "</feed>"
	if !bytes.HasSuffix(bytes.TrimSpace(b), []byte(closeFeed)) {
		return nil, errors.New("not a whole Atom feed")
	}
	at := 0
	for range n {
		i := bytes.Index(b[at:], []byte(closeEntry))
		if i < 0 {
			return b, nil
		}
		at += i + len(closeEntry)
	}
	return append(bytes.Clone(b[:at]), closeFeed...), nil
}

var entityRE = regexp.MustCompile(`^&(#[0-9]+|#x[0-9a-fA-F]+|amp|lt|gt|quot|apos);`)

// escapeBareAmps escapes every "&" that starts no XML entity. CDATA is left as it is: an "&" is itself there.
func escapeBareAmps(b []byte) []byte {
	var out bytes.Buffer
	for len(b) > 0 {
		i := bytes.IndexAny(b, "&<")
		if i < 0 {
			break
		}
		out.Write(b[:i])
		b = b[i:]
		if bytes.HasPrefix(b, []byte("<![CDATA[")) {
			end := bytes.Index(b, []byte("]]>"))
			if end < 0 {
				break
			}
			out.Write(b[:end+3])
			b = b[end+3:]
			continue
		}
		if b[0] == '&' && !entityRE.Match(b[:min(len(b), 12)]) {
			out.WriteString("&amp;")
		} else {
			out.WriteByte(b[0])
		}
		b = b[1:]
	}
	out.Write(b)
	return out.Bytes()
}

var (
	blockRE = regexp.MustCompile(`(?i)</?(p|div|br|li|ul|ol|tr|h[1-6])\b[^>]*>`)
	tagRE   = regexp.MustCompile(`<[^>]*>`)
	spaceRE = regexp.MustCompile(`[\s\x{00a0}]+`)
)

// plain turns HTML into text: a line per block, no tags, no control characters.
func plain(s string) string {
	s = strings.NewReplacer("<![CDATA[", "", "]]>", "").Replace(s)
	s = tagRE.ReplaceAllString(blockRE.ReplaceAllString(s, "\n"), "")
	s = html.UnescapeString(s)
	var lines []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = oneLine(l); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case r < 0x20 || r == 0x7f || r >= 0x80 && r < 0xa0 || r >= 0x200b && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069:
			return -1 // control characters, and those that hide text or turn its direction
		}
		return r
	}, s)
	return strings.TrimSpace(spaceRE.ReplaceAllString(s, " "))
}

var (
	// RackNerd writes "UPDATE: ...", "UPDATE 9:00 AM PT: ..." or "UPDATE - SERVICES RESTORED: ..." in the text; Contabo a heading, "Update 29.12.2026 05:23 pm (UTC+1)", with the text on the next lines.
	inlineUpdateRE = regexp.MustCompile(`\bUPDATE\b(?: ?[#(]?\d+\)?(?::\d\d[^:\n]{0,20})?)? ?:|\bUPDATE - `)
	headUpdateRE   = regexp.MustCompile(`^Update \d[^\n]{0,60}$`)
	// The headings and fields of Contabo's entries that say nothing.
	emptyLineRE = regexp.MustCompile(`^(Description|Estimated duration|0 minutes)$`)
)

// splitUpdates parts a notice's first text from its updates. An update that repeats an earlier one word for word is dropped.
func splitUpdates(body string) (string, []string) {
	body = inlineUpdateRE.ReplaceAllString(body, "\n\x00")
	parts, cur := []string{}, []string{}
	flush := func() { parts, cur = append(parts, strings.Join(cur, "\n")), nil }
	for l := range strings.SplitSeq(body, "\n") {
		rest, inline := strings.CutPrefix(l, "\x00")
		head := headUpdateRE.MatchString(l)
		if inline || head {
			flush()
		}
		if l = strings.TrimSpace(rest); l != "" && !head && !emptyLineRE.MatchString(l) {
			cur = append(cur, l)
		}
	}
	flush()
	var updates []string
	seen := map[string]bool{}
	for _, u := range parts[1:] {
		if u != "" && !seen[u] {
			seen[u] = true
			updates = append(updates, u)
		}
	}
	return parts[0], updates
}
