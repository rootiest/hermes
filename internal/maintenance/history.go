// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package maintenance

import (
	"slices"
	"time"
)

// maxPast is how many ended windows are kept.
const maxPast = 200

// How a window ended.
const (
	EndedByHand  = "closed by hand"
	EndedReboot  = "closed after the reboot"
	EndedByTime  = "its time was up"
	EndedNotOpen = "planned but never opened: Hermes was not running"
)

// Past is a window that has ended, with what it held. The notification log, which has the messages themselves, is pruned after two weeks; this is not.
type Past struct {
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	How     string    `json:"how"`
	Reason  string    `json:"reason,omitempty"`
	Held    int       `json:"held"`
	Kinds   []string  `json:"kinds,omitempty"` // the messages held, one line for each kind
}

// HistoryPath is where the ended windows of the host with the window file path are kept.
func HistoryPath(path string) string {
	if path == "" {
		return ""
	}
	return path + ".history"
}

// History lists the ended windows, the newest first.
func History(path string) ([]Past, error) {
	var all []Past
	if err := readJSON(HistoryPath(path), &all); err != nil {
		return nil, err
	}
	slices.Reverse(all)
	return all, nil
}

// Remember adds an ended window to the history, once: a window whose time was up stays in its file, where the daemon and the next command both find it.
func Remember(path string, p Past) error {
	return locked(path, func() error {
		var all []Past
		if err := readJSON(HistoryPath(path), &all); err != nil {
			return err
		}
		if slices.ContainsFunc(all, func(o Past) bool { return o.Started.Equal(p.Started) }) {
			return nil
		}
		all = append(all, p)
		return writeJSON(HistoryPath(path), all[max(0, len(all)-maxPast):])
	})
}
