// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package maintenance is the per-host maintenance window (docs/maintenance.md): a file that says "this host is being worked on until T", which the
// notification engine and the bash monitors read to hold their alerts. The file is one line, `<until> <started> <reason>` (epoch seconds, then free
// text), so a bash script can read it with no Hermes binary at all.
package maintenance

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// Max is the longest window one `on` may open. A window that ends by itself is the whole point: a forgotten one must not blind the host for days.
	Max = 24 * time.Hour
	// Min stops `on 0` and a mistyped unit from opening a window that has closed before the next check.
	Min = time.Minute
)

// State is what the file says at one moment.
type State struct {
	Active  bool      `json:"active"`
	Until   time.Time `json:"until,omitempty"`
	Started time.Time `json:"started,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	// Expired is true for a file whose window has ended and that nobody removed yet; Active is false then.
	Expired bool `json:"expired,omitempty"`
}

// Remaining is how long the window has left at now (zero when it is not active).
func (s State) Remaining(now time.Time) time.Duration {
	if !s.Active || !now.Before(s.Until) {
		return 0
	}
	return s.Until.Sub(now)
}

// Read reports the window at now. A missing file is no window. A file that cannot be understood is also no window, with the error: the check fails
// open, because an alert that is wrongly sent costs a glance and one that is wrongly held can cost an outage.
func Read(path string, now time.Time) (State, error) {
	if path == "" {
		return State{}, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, err
	}
	st, err := parse(string(b))
	if err != nil {
		return State{}, fmt.Errorf("%s: %w", path, err)
	}
	if !now.Before(st.Until) {
		st.Expired = true
		return st, nil
	}
	st.Active = true
	return st, nil
}

func parse(s string) (State, error) {
	f := strings.Fields(strings.SplitN(s, "\n", 2)[0])
	if len(f) < 2 {
		return State{}, errors.New("expected \"<until> <started> [reason]\"")
	}
	until, err1 := strconv.ParseInt(f[0], 10, 64)
	started, err2 := strconv.ParseInt(f[1], 10, 64)
	if err1 != nil || err2 != nil || until <= 0 || started <= 0 {
		return State{}, errors.New("until and started must be epoch seconds")
	}
	return State{Until: time.Unix(until, 0).UTC(), Started: time.Unix(started, 0).UTC(), Reason: strings.Join(f[2:], " ")}, nil
}

// ParseDuration reads a window length: a Go duration ("30m", "1h30m") or whole days ("1d"), within Min and Max.
func ParseDuration(s string) (time.Duration, error) {
	var d time.Duration
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil {
			return 0, fmt.Errorf("%q is not a duration (try 30m, 2h, 1d)", s)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("%q is not a duration (try 30m, 2h, 1d)", s)
		}
	}
	if d < Min || d > Max {
		return 0, fmt.Errorf("a window is between %s and %s, not %s", Min, Max, s)
	}
	return d, nil
}

// Open starts a window of length d at now, or extends an active one (keeping its Started time, and its reason when the new one is empty). The reason is one line.
func Open(path string, now time.Time, d time.Duration, reason string) (State, error) {
	if path == "" {
		return State{}, errors.New("no home directory to keep the maintenance file in")
	}
	if d < Min || d > Max {
		return State{}, fmt.Errorf("a window is between %s and %s, not %s", Min, Max, d)
	}
	reason = strings.Join(strings.Fields(reason), " ")
	started := now.UTC().Truncate(time.Second)
	if cur, err := Read(path, now); err == nil && cur.Active {
		started = cur.Started
		if reason == "" {
			reason = cur.Reason
		}
	}
	st := State{Active: true, Until: now.Add(d).UTC().Truncate(time.Second), Started: started, Reason: reason}
	line := fmt.Sprintf("%d %d %s\n", st.Until.Unix(), st.Started.Unix(), reason)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return State{}, err
	}
	// write beside it and rename, so a bash monitor reading at that moment sees the old window or the new one, never half a line
	tmp, err := os.CreateTemp(filepath.Dir(path), ".maintenance-*")
	if err != nil {
		return State{}, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(line); err != nil {
		tmp.Close()
		return State{}, err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return State{}, err
	}
	if err := tmp.Close(); err != nil {
		return State{}, err
	}
	return st, os.Rename(tmp.Name(), path)
}

// Close ends the window now. It is not an error that there was none.
func Close(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Notice is the status page message a window posted (`hermes maintenance on --notice`), kept beside the window file so that `done` can withdraw it and an extended
// window can post it again with its new end. The window file stays one line for the bash monitors; this file is Hermes's alone.
type Notice struct {
	ID       string   `json:"id"`
	To       []string `json:"to"`
	Severity string   `json:"severity"`
	Text     string   `json:"text"`
}

// NoticePath is where the notice of the window at path is kept.
func NoticePath(path string) string {
	if path == "" {
		return ""
	}
	return path + ".notice"
}

// ReadNotice reads the notice of the window at path; nil when there is none.
func ReadNotice(path string) (*Notice, error) {
	b, err := os.ReadFile(NoticePath(path))
	if errors.Is(err, os.ErrNotExist) || path == "" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var n Notice
	if err := json.Unmarshal(b, &n); err != nil || n.ID == "" {
		return nil, fmt.Errorf("%s: not a notice", NoticePath(path))
	}
	return &n, nil
}

// WriteNotice records the notice of the window at path, replacing any.
func WriteNotice(path string, n Notice) error { return writeJSON(NoticePath(path), n) }

// writeJSON writes v to file beside it and renames it into place.
func writeJSON(file string, v any) error {
	if file == "" {
		return errors.New("no home directory to keep the maintenance files in")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".maintenance-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

// ClearNotice forgets the notice of the window at path. It is not an error that there was none.
func ClearNotice(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(NoticePath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Reboot says the window at path closes itself once the host has rebooted and is healthy again (`hermes maintenance on --until-reboot`): the daemon, starting
// on a boot other than BootID, waits for its checks to pass and then does what `hermes maintenance done` does, posting Complete for For to To when Complete is set.
type Reboot struct {
	BootID   string        `json:"boot_id"`
	Complete string        `json:"complete,omitempty"`
	For      time.Duration `json:"for,omitempty"`
	To       []string      `json:"to,omitempty"`
}

// BootIDFile is where the kernel says which boot this is (a variable for the tests).
var BootIDFile = "/proc/sys/kernel/random/boot_id"

// BootID reads which boot this is.
func BootID() (string, error) {
	b, err := os.ReadFile(BootIDFile)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", fmt.Errorf("%s is empty", BootIDFile)
	}
	return id, nil
}

// RebootPath is where the reboot record of the window at path is kept.
func RebootPath(path string) string {
	if path == "" {
		return ""
	}
	return path + ".reboot"
}

// ReadReboot reads the reboot record of the window at path; nil when there is none.
func ReadReboot(path string) (*Reboot, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(RebootPath(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Reboot
	if err := json.Unmarshal(b, &r); err != nil || r.BootID == "" {
		return nil, fmt.Errorf("%s: not a reboot record", RebootPath(path))
	}
	return &r, nil
}

// WriteReboot records that the window at path closes itself after a reboot, replacing any record.
func WriteReboot(path string, r Reboot) error { return writeJSON(RebootPath(path), r) }

// ClearReboot forgets the reboot record of the window at path. It is not an error that there was none.
func ClearReboot(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(RebootPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
