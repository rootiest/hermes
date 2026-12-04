// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package digest

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"time"
)

// States of an issue, as its tag in the digest says it.
const (
	Broken  = "Broken"  // the default: nothing says it is fixed
	Fixed   = "Fixed"   // Hermes knows it no longer holds, or the owner said so and it has not happened since
	Ignored = "Ignored" // put off by the owner until a date (never a critical issue)
)

// Tag is what the owner said of an issue.
type Tag struct {
	State string    `json:"state"` // Fixed or Ignored
	At    time.Time `json:"at"`
	Until time.Time `json:"until,omitempty"` // Ignored only
}

// countRE finds the counts and sizes in a text ("5.0 GB free", "(3 errors"), which change while the issue stays the same. A number that is part of a
// name (node1) is not one.
var countRE = regexp.MustCompile(`(^|[\s(])\d[\d.,:%]*`)

// IssueID names an issue the same way every week: by its host and what it is about.
func IssueID(host, about string) string {
	h := sha256.Sum256([]byte(host + "\x00" + countRE.ReplaceAllString(about, "${1}#")))
	return hex.EncodeToString(h[:3])
}

// stateOf is an issue's state: last is when it last happened (now, for what is wrong now), fixed whether Hermes knows that it no longer holds.
func stateOf(t Tag, severity string, last, now time.Time, fixed bool) string {
	switch {
	case fixed, t.State == Fixed && !last.After(t.At):
		return Fixed
	case t.State == Ignored && severity != "critical" && now.Before(t.Until):
		return Ignored
	}
	return Broken
}
