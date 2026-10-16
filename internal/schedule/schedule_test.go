// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package schedule

import (
	"testing"
	"time"
)

func TestParseRejects(t *testing.T) {
	for _, bad := range []string{
		"", "hourly", "every", "every 30s", "every 721h", "every soon", "daily", "daily 4:13", "daily 24:00", "daily 12:60",
		"daily 12-30", "sun", "sunday 04:13", "funday 04:13", "mon 04:13 extra", "every 1h 2h",
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) should fail", bad)
		}
	}
}

func TestParseCanonicalForms(t *testing.T) {
	for in, want := range map[string]string{
		"every 1h":      "every 1h0m0s",
		"EVERY 90m":     "every 1h30m0s",
		"daily 04:13":   "daily 04:13",
		"  sun   04:13": "sun 04:13",
		"Sat 23:59":     "sat 23:59",
	} {
		s, err := Parse(in)
		if err != nil || s.String() != want {
			t.Errorf("Parse(%q) = %q, %v; want %q", in, s.String(), err, want)
		}
		if again, err := Parse(s.String()); err != nil || again != s {
			t.Errorf("%q does not round-trip: %v", s.String(), err)
		}
	}
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestNext(t *testing.T) {
	// 2026-10-16 is a Friday.
	for _, c := range []struct{ sched, after, want string }{
		{"every 1h", "2026-10-16T10:15:00Z", "2026-10-16T11:15:00Z"},
		{"daily 04:13", "2026-10-16T04:12:59Z", "2026-10-16T04:13:00Z"},
		{"daily 04:13", "2026-10-16T04:13:00Z", "2026-10-17T04:13:00Z"}, // strictly after
		{"daily 04:13", "2026-10-16T23:59:00Z", "2026-10-17T04:13:00Z"},
		{"sun 04:13", "2026-10-16T10:00:00Z", "2026-10-18T04:13:00Z"},
		{"sun 04:13", "2026-10-18T04:13:00Z", "2026-10-25T04:13:00Z"},
		{"sun 04:13", "2026-10-18T04:12:00Z", "2026-10-18T04:13:00Z"},
		{"fri 04:13", "2026-10-16T10:00:00Z", "2026-10-23T04:13:00Z"}, // today's slot has passed
		{"fri 23:00", "2026-10-16T10:00:00Z", "2026-10-16T23:00:00Z"},
		{"mon 00:00", "2026-12-28T00:00:00Z", "2027-01-04T00:00:00Z"},        // across the year end
		{"daily 12:00", "2026-10-16T12:00:00+02:00", "2026-10-16T12:00:00Z"}, // an after in another zone is read in UTC (10:00Z)
	} {
		s, err := Parse(c.sched)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Next(at(c.after)); !got.Equal(at(c.want)) {
			t.Errorf("%s after %s: got %s, want %s", c.sched, c.after, got.Format(time.RFC3339), c.want)
		}
	}
}

func TestEvery(t *testing.T) {
	s, _ := Parse("every 15m")
	if d, ok := s.Every(); !ok || d != 15*time.Minute {
		t.Errorf("Every() = %v, %v", d, ok)
	}
	s, _ = Parse("daily 01:00")
	if _, ok := s.Every(); ok {
		t.Error("a daily schedule is not an interval")
	}
}
