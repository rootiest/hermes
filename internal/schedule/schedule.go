// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package schedule parses the schedules of Hermes's maintenance tasks. They are deliberately small, all in UTC:
//
//	every 90m        every duration (at least a minute, at most 30 days), counted from the last run
//	daily 04:13      every day at that time
//	sun 04:13        every week on that day (mon tue wed thu fri sat sun) at that time
package schedule

import (
	"fmt"
	"strings"
	"time"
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
}

// Parse reads a schedule in the forms above.
func Parse(s string) (Schedule, error) {
	f := strings.Fields(strings.ToLower(s))
	if len(f) != 2 {
		return Schedule{}, fmt.Errorf("schedule %q: want \"every <duration>\", \"daily HH:MM\" or \"<mon..sun> HH:MM\"", s)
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
		return Schedule{daily: true, hour: h, mn: m}, nil
	}
	wd, ok := weekdays[f[0]]
	if !ok {
		return Schedule{}, fmt.Errorf("schedule %q: %q is not every, daily or a weekday (mon..sun)", s, f[0])
	}
	return Schedule{weekday: wd, hour: h, mn: m}, nil
}

// Every reports the interval of an "every" schedule.
func (s Schedule) Every() (time.Duration, bool) { return s.every, s.every > 0 }

// Next is the first time strictly after `after` that the schedule fires. For "every" it is after plus the interval; the scheduler anchors that
// on the last run instead. Times are UTC.
func (s Schedule) Next(after time.Time) time.Time {
	after = after.UTC()
	if s.every > 0 {
		return after.Add(s.every)
	}
	t := time.Date(after.Year(), after.Month(), after.Day(), s.hour, s.mn, 0, 0, time.UTC)
	if s.daily {
		if !t.After(after) {
			t = t.AddDate(0, 0, 1)
		}
		return t
	}
	t = t.AddDate(0, 0, (int(s.weekday)-int(t.Weekday())+7)%7)
	if !t.After(after) {
		t = t.AddDate(0, 0, 7)
	}
	return t
}

// String is the canonical form.
func (s Schedule) String() string {
	switch {
	case s.every > 0:
		return "every " + s.every.String()
	case s.daily:
		return fmt.Sprintf("daily %02d:%02d", s.hour, s.mn)
	}
	return fmt.Sprintf("%s %02d:%02d", strings.ToLower(s.weekday.String()[:3]), s.hour, s.mn)
}
