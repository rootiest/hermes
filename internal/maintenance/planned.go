// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package maintenance

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// MaxAhead is how far ahead a window may be planned: a mistyped year must not wait unseen.
const MaxAhead = 90 * 24 * time.Hour

// Plan is a window that opens later (`hermes maintenance on --from`). Plans are kept beside the window file, which says only what is open now, so the bash
// monitors know nothing of them: the daemon opens the window when its time comes.
type Plan struct {
	ID     int       `json:"id"`
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Reason string    `json:"reason"`
	Notice *Notice   `json:"notice,omitempty"`       // without an id: it is posted when the window opens
	Reboot *Reboot   `json:"until_reboot,omitempty"` // without a boot id: it is the boot the window opens on
}

// plans is the file: the last number given, so that a number never means another window later, and the plans by their start.
type plans struct {
	Last  int    `json:"last"`
	Plans []Plan `json:"plans"`
}

// PlansPath is where the planned windows of the host with the window file path are kept.
func PlansPath(path string) string {
	if path == "" {
		return ""
	}
	return path + ".planned"
}

func readPlans(path string) (plans, error) {
	var p plans
	err := readJSON(PlansPath(path), &p)
	return p, err
}

// Plans lists the planned windows, the next one first.
func Plans(path string) ([]Plan, error) {
	p, err := readPlans(path)
	return p.Plans, err
}

// AddPlan plans a window and returns it with its number. Two planned windows may not overlap: a host has one window at a time.
func AddPlan(path string, now time.Time, p Plan) (Plan, error) {
	p.Start, p.End = p.Start.UTC().Truncate(time.Second), p.End.UTC().Truncate(time.Second)
	switch d := p.End.Sub(p.Start); {
	case d < Min || d > Max:
		return p, fmt.Errorf("a window is between %s and %s, not %s", Min, Max, d)
	case p.Start.Sub(now) > MaxAhead:
		return p, fmt.Errorf("a window can be planned at most %d days ahead", int(MaxAhead.Hours()/24))
	}
	err := locked(path, func() error {
		all, err := readPlans(path)
		if err != nil {
			return err
		}
		for _, o := range all.Plans {
			if p.Start.Before(o.End) && o.Start.Before(p.End) {
				return fmt.Errorf("it overlaps planned window #%d; cancel that one first", o.ID)
			}
		}
		all.Last++
		p.ID = all.Last
		all.Plans = append(all.Plans, p)
		slices.SortFunc(all.Plans, func(a, b Plan) int { return a.Start.Compare(b.Start) })
		return writeJSON(PlansPath(path), all)
	})
	return p, err
}

// CancelPlan forgets a planned window; false when there is none with that number.
func CancelPlan(path string, id int) (Plan, bool, error) {
	got, err := takePlans(path, func(p Plan) bool { return p.ID == id })
	if err != nil || len(got) == 0 {
		return Plan{}, false, err
	}
	return got[0], true, nil
}

// DuePlans takes out the planned windows whose start has come. They are gone from the file before they are opened, so a window that cannot be opened is not
// tried, and its notice posted, again and again: at worst an alert is sent that was to be held.
func DuePlans(path string, now time.Time) ([]Plan, error) {
	return takePlans(path, func(p Plan) bool { return !now.Before(p.Start) })
}

func takePlans(path string, take func(Plan) bool) ([]Plan, error) {
	if all, err := readPlans(path); err != nil || !slices.ContainsFunc(all.Plans, take) {
		return nil, err
	}
	var got []Plan
	err := locked(path, func() error {
		all, err := readPlans(path)
		if err != nil {
			return err
		}
		keep := []Plan{}
		for _, p := range all.Plans {
			if take(p) {
				got = append(got, p)
			} else {
				keep = append(keep, p)
			}
		}
		all.Plans = keep
		return writeJSON(PlansPath(path), all)
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

// readJSON reads what writeJSON wrote into v, which stays as it is when there is no file.
func readJSON(file string, v any) error {
	if file == "" {
		return nil
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

// locked runs f while no other Hermes, the daemon or a command, changes the plans or the history of the window at path.
func locked(path string, f func() error) error {
	if path == "" {
		return errors.New("no home directory to keep the maintenance files in")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	l, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close() // which unlocks it
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return f()
}
