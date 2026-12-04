// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package schedule parses the schedules of Hermes's maintenance tasks. They are deliberately small, in UTC unless a zone is given:
//
//	every 90m                    every duration (at least a minute, at most 30 days), counted from the last run
//	daily 04:13                  every day at that time (UTC)
//	sun 04:13                    every week on that day (mon tue wed thu fri sat sun) at that time (UTC)
//	mon 10:00 America/New_York   the same at that time in an IANA zone, which follows its daylight saving changes
package schedule

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // a zone is known on a host without the system's zone files
)

// Limits of an "every" schedule.
const (
	MinEvery = time.Minute
	MaxEvery = 30 * 24 * time.Hour
)

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

// Schedule is one parsed schedule.
type Schedule struct {
	every    time.Duration // > 0: an interval
	daily    bool
	weekday  time.Weekday // used when !daily and every == 0
	hour, mn int
	loc      *time.Location // the zone of a daily or weekday time; nil is UTC
}

// Parse reads a schedule in the forms above.
func Parse(s string) (Schedule, error) {
	raw := strings.Fields(s)
	f := strings.Fields(strings.ToLower(s))
	if len(f) != 2 && len(f) != 3 {
		return Schedule{}, fmt.Errorf("schedule %q: want \"every <duration>\", \"daily HH:MM [zone]\" or \"<mon..sun> HH:MM [zone]\"", s)
	}
	var loc *time.Location
	if len(f) == 3 {
		if f[0] == "every" {
			return Schedule{}, fmt.Errorf("schedule %q: an every schedule takes no zone", s)
		}
		l, err := time.LoadLocation(raw[2])
		if err != nil || raw[2] == "" || raw[2] == "Local" {
			return Schedule{}, fmt.Errorf("schedule %q: %q is not a time zone (an IANA name such as America/New_York)", s, raw[2])
		}
		if l.String() != "UTC" {
			loc = l
		}
	}
	if f[0] == "every" {
		d, err := time.ParseDuration(f[1])
		if err != nil {
			return Schedule{}, fmt.Errorf("schedule %q: %v", s, err)
		}
		if d < MinEvery || d > MaxEvery {
			return Schedule{}, fmt.Errorf("schedule %q: the interval must be between %v and %v", s, MinEvery, MaxEvery)
		}
		return Schedule{every: d}, nil
	}
	var h, m int
	if len(f[1]) != 5 || f[1][2] != ':' {
		return Schedule{}, fmt.Errorf("schedule %q: the time must be HH:MM (UTC)", s)
	}
	if _, err := fmt.Sscanf(f[1], "%02d:%02d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return Schedule{}, fmt.Errorf("schedule %q: %q is not a time of day (HH:MM, 00:00 to 23:59)", s, f[1])
	}
	if f[0] == "daily" {
		return Schedule{daily: true, hour: h, mn: m, loc: loc}, nil
	}
	wd, ok := weekdays[f[0]]
	if !ok {
		return Schedule{}, fmt.Errorf("schedule %q: %q is not every, daily or a weekday (mon..sun)", s, f[0])
	}
	return Schedule{weekday: wd, hour: h, mn: m, loc: loc}, nil
}

// Every reports the interval of an "every" schedule.
func (s Schedule) Every() (time.Duration, bool) { return s.every, s.every > 0 }

// Next is the first time strictly after `after` that the schedule fires, in UTC. For "every" it is after plus the interval; the scheduler anchors
// that on the last run instead. A time in a zone is the wall-clock time there, so it moves in UTC when the zone changes to or from daylight saving. On
// the day the clocks go forward, a time in the skipped hour fires an hour later (02:30 becomes 03:30); on the day they go back, a time in the
// repeated hour fires once.
func (s Schedule) Next(after time.Time) time.Time {
	after = after.UTC()
	if s.every > 0 {
		return after.Add(s.every)
	}
	loc := s.loc
	if loc == nil {
		loc = time.UTC
	}
	local := after.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC) // a calendar day, counted without the zone's shifts
	if !s.daily {
		day = day.AddDate(0, 0, (int(s.weekday)-int(day.Weekday())+7)%7)
	}
	step := 7
	if s.daily {
		step = 1
	}
	for {
		t := time.Date(day.Year(), day.Month(), day.Day(), s.hour, s.mn, 0, 0, loc)
		if w := t.In(loc); w.Hour() != s.hour || w.Minute() != s.mn {
			// the time does not exist that day (the clocks went forward over it) and Go placed it before the gap: move it past the gap
			_, before := t.Zone()
			_, later := t.Add(12 * time.Hour).Zone()
			t = t.Add(time.Duration(later-before) * time.Second)
		}
		if t.After(after) {
			return t.UTC()
		}
		day = day.AddDate(0, 0, step)
	}
}

// String is the canonical form.
func (s Schedule) String() string {
	switch {
	case s.every > 0:
		return "every " + s.every.String()
	}
	out := fmt.Sprintf("%s %02d:%02d", strings.ToLower(s.weekday.String()[:3]), s.hour, s.mn)
	if s.daily {
		out = fmt.Sprintf("daily %02d:%02d", s.hour, s.mn)
	}
	if s.loc != nil {
		out += " " + s.loc.String()
	}
	return out
}
