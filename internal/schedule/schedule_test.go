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

func TestAZoneFollowsItsDaylightSaving(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	mon, err := Parse("mon 10:00 America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	if mon.String() != "mon 10:00 America/New_York" {
		t.Errorf("canonical form keeps the zone's case: %q", mon.String())
	}
	daily2, _ := Parse("daily 02:30 America/New_York")
	daily1, _ := Parse("daily 01:30 America/New_York")
	for name, c := range map[string]struct {
		s           Schedule
		after, want string
	}{
		"winter: 10:00 EST is 15:00 UTC":           {mon, "2026-12-04T12:00:00Z", "2026-12-07T15:00:00Z"},
		"summer: 10:00 EDT is 14:00 UTC":           {mon, "2026-06-01T00:00:00Z", "2026-06-01T14:00:00Z"},
		"the Monday after the clocks go forward":   {mon, "2026-03-06T00:00:00Z", "2026-03-09T14:00:00Z"},
		"the Monday after the clocks go back":      {mon, "2026-10-30T00:00:00Z", "2026-11-02T15:00:00Z"},
		"later the same Monday is next week":       {mon, "2026-12-07T15:00:00Z", "2026-12-14T15:00:00Z"},
		"a skipped time fires an hour later":       {daily2, "2026-03-08T06:00:00Z", "2026-03-08T07:30:00Z"},
		"the day after the skip is back to normal": {daily2, "2026-03-08T07:30:00Z", "2026-03-09T06:30:00Z"},
	} {
		if got := c.s.Next(at(c.after)); !got.Equal(at(c.want)) || got.Location() != time.UTC {
			t.Errorf("%s: got %s, want %s", name, got, c.want)
		}
	}
	// the repeated hour in autumn fires once: the next run after it is the following day
	first := daily1.Next(at("2026-11-01T04:00:00Z"))
	if first.Format("2006-01-02") != "2026-11-01" {
		t.Fatalf("01:30 on the day the clocks go back: %s", first)
	}
	if second := daily1.Next(first); second.Format("2006-01-02") != "2026-11-02" || !second.Equal(at("2026-11-02T06:30:00Z")) {
		t.Errorf("fires twice on the day the clocks go back: %s then %s", first, second)
	}
	// UTC written out is the same as no zone
	if u, err := Parse("daily 04:13 UTC"); err != nil || u.String() != "daily 04:13" {
		t.Errorf("UTC zone: %v %q", err, u.String())
	}
	for _, bad := range []string{"every 1h UTC", "mon 10:00 Mars/Olympus", "mon 10:00 Local", "mon 10:00 America/New_York extra"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}
