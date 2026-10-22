// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// The hand-over between a group's bash watcher and Hermes (docs/m4.md, M4e). One decider per group, ever: Hermes acts only once the watcher's cron
// line is off, and the line goes back on only once Hermes has nothing open. Both happen between requests, with the watcher's own lock held (the
// watcher exits quietly when it cannot take it), so the two never decide at once.

// ErrLockBusy is a lock that somebody else holds.
var ErrLockBusy = errors.New("the lock is held")

// bashStateFiles are the files core.sh keeps while a request is open or the home has been seen down or back: a watcher that has any of them is in
// the middle of something, and its state does not pass to Hermes.
var bashStateFiles = []string{".down-since", ".req-id", ".req-at", ".req-sent", ".rejected", ".remind",
	".up-since", ".fb-req-id", ".fb-req-at", ".fb-req-sent", ".fb-rejected", ".fb-remind"}

// BashBusy lists what shows that the bash watcher is in the middle of something: its state files in dir, and the group's promoted marker.
func BashBusy(dir, marker string) []string {
	var busy []string
	for _, f := range bashStateFiles {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			busy = append(busy, f)
		}
	}
	if marker != "" {
		if _, err := os.Stat(marker); err == nil {
			busy = append(busy, "the promoted marker "+marker)
		}
	}
	return busy
}

// takeoverPrefix marks a cron line the takeover commented out, so that the handback puts back exactly those and no other.
func takeoverPrefix(group string, now time.Time) string {
	return fmt.Sprintf("#takeover %s %s: ", group, now.UTC().Format("20060102T1504Z"))
}

func isCommentOrBlank(line string) bool {
	t := strings.TrimSpace(line)
	return t == "" || strings.HasPrefix(t, "#")
}

// WatcherLines counts the cron lines that mention the watcher's script: active ones, and commented ones (by anybody).
func WatcherLines(crontab, script string) (active, commented int) {
	base := filepath.Base(script)
	for _, line := range strings.Split(crontab, "\n") {
		if !strings.Contains(line, base) {
			continue
		}
		if isCommentOrBlank(line) {
			commented++
		} else {
			active++
		}
	}
	return active, commented
}

// CommentWatcher comments out the active cron lines that run the watcher's script, each marked as the takeover's, and says how many.
func CommentWatcher(crontab, script, group string, now time.Time) (string, int) {
	base := filepath.Base(script)
	lines := strings.Split(crontab, "\n")
	n := 0
	for i, line := range lines {
		if strings.Contains(line, base) && !isCommentOrBlank(line) {
			lines[i] = takeoverPrefix(group, now) + line
			n++
		}
	}
	return strings.Join(lines, "\n"), n
}

// RestoreWatcher puts back the lines CommentWatcher commented out, and says how many. A line the takeover did not comment out is left as it is.
func RestoreWatcher(crontab, group string) (string, int) {
	re := regexp.MustCompile(`^#takeover ` + regexp.QuoteMeta(group) + ` \S+: `)
	lines := strings.Split(crontab, "\n")
	n := 0
	for i, line := range lines {
		if loc := re.FindStringIndex(line); loc != nil {
			lines[i] = line[loc[1]:]
			n++
		}
	}
	return strings.Join(lines, "\n"), n
}

// Crontab is the decider's own crontab.
type Crontab interface {
	Read() (string, error)
	Write(string) error
}

// Handover is everything a takeover or a handback needs; the command fills it in, the tests fake it.
type Handover struct {
	Group    string
	Script   string // the bash watcher's script, absolute
	Dir      string // its state directory, absolute
	LockName string // the file in Dir the watcher holds with flock while it runs
	Marker   string // the group's promoted marker, absolute
	File     string // TakeoverPath
	By       string

	ReadyFile  string // ReadyPath: the live runner's sign of life
	Killed     func() bool
	Observe    func(context.Context) Obs
	PlansBuild func() error // both the promote and the failback plan build from this manifest, on this host
	// Standby is the standby readiness check (internal/standby): the failures that mean this backup cannot start the group's services. nil: none.
	Standby func(context.Context) ([]string, error)
	Crontab Crontab
	// Flock takes the lock at path, waiting up to wait; ErrLockBusy when it cannot. The release puts it back.
	Flock func(path string, wait time.Duration) (release func(), err error)
	// RunLock is the live runner's lock file: a run holds it, so a handback waits for the run in progress and none starts meanwhile.
	RunLock string
	DB      *state.DB
	// Backup keeps a copy of the crontab before it is changed and says where.
	Backup func(label, content string) (string, error)
	Now    func() time.Time
	// Wait is how long the watcher's lock may take (a watcher that is running): 90 s by default.
	Wait time.Duration
}

func (h *Handover) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func (h *Handover) wait() time.Duration {
	if h.Wait > 0 {
		return h.Wait
	}
	return 90 * time.Second
}

// Refusal is why a takeover or a handback did not happen: nothing was changed.
type Refusal struct{ Reasons []string }

func (r *Refusal) Error() string { return "refused: " + strings.Join(r.Reasons, "; ") }

func (h *Handover) event(ctx context.Context, kind, detail string) {
	if h.DB != nil {
		_ = h.DB.RecordFailoverEvent(ctx, state.FailoverEvent{Group: h.Group, At: h.now(), Kind: kind, Detail: detail})
	}
}

// TakeoverProblems are the reasons a takeover cannot happen now, from what can be read without the watcher's lock (the command's --check, and the
// first half of the takeover itself); none means it can.
func (h *Handover) TakeoverProblems(ctx context.Context) []string {
	var p []string
	if t, on, err := ReadTakeover(h.File); err != nil {
		p = append(p, err.Error())
	} else if on {
		p = append(p, fmt.Sprintf("group %s is already taken over (by %s, since %s UTC)", h.Group, t.By, t.Since.UTC().Format("2006-01-02 15:04")))
	}
	if h.Killed != nil && h.Killed() {
		p = append(p, "the kill switch is set")
	}
	if h.ReadyFile != "" {
		if st, err := os.Stat(h.ReadyFile); err != nil || h.now().Sub(st.ModTime()) > 3*LiveEvery {
			p = append(p, "the live decider of group "+h.Group+" is not running here (Hermes needs its host key, notifications and a lending window): nothing would decide after the watcher is off")
		}
	}
	if o := h.Observe(ctx); o.HTTP != Up || o.Tailscale != Up || o.Pool != PoolHealthy {
		p = append(p, "the home is not healthy by all three checks: "+o.String())
	}
	if h.PlansBuild != nil {
		if err := h.PlansBuild(); err != nil {
			p = append(p, "a plan cannot be built: "+err.Error())
		}
	}
	if h.Standby != nil {
		if fails, err := h.Standby(ctx); err != nil {
			p = append(p, "the standby readiness check could not run: "+err.Error())
		} else {
			for _, f := range fails {
				p = append(p, "the standby is not ready: "+f)
			}
		}
	}
	if busy := BashBusy(h.Dir, h.Marker); len(busy) > 0 {
		p = append(p, "the bash watcher is in the middle of something ("+strings.Join(busy, ", ")+")")
	}
	if ct, err := h.Crontab.Read(); err != nil {
		p = append(p, "the crontab cannot be read: "+err.Error())
	} else if active, commented := WatcherLines(ct, h.Script); active+commented == 0 {
		p = append(p, "no cron line mentions "+filepath.Base(h.Script)+": the manifest's watcher is not this host's")
	}
	return p
}

// Takeover switches the bash watcher off and Hermes on. It refuses (changing nothing) unless the group is idle; with the watcher's lock held it
// looks again, comments out its cron line (the crontab kept first) and writes the takeover file.
func (h *Handover) Takeover(ctx context.Context) error {
	if p := h.TakeoverProblems(ctx); len(p) > 0 {
		return &Refusal{p}
	}
	release, err := h.Flock(filepath.Join(h.Dir, h.LockName), h.wait())
	if err != nil {
		return &Refusal{[]string{"the bash watcher is running and did not finish within " + h.wait().String() + ": " + err.Error()}}
	}
	defer release()
	// under the lock a run that started a moment ago has finished and a new one cannot start: this is what the watcher is really doing
	if busy := BashBusy(h.Dir, h.Marker); len(busy) > 0 {
		return &Refusal{[]string{"the bash watcher is in the middle of something (" + strings.Join(busy, ", ") + ")"}}
	}
	ct, err := h.Crontab.Read()
	if err != nil {
		return fmt.Errorf("reading the crontab: %w", err)
	}
	next, n := CommentWatcher(ct, h.Script, h.Group, h.now())
	if n > 0 {
		kept, err := h.Backup("takeover-"+h.Group, ct)
		if err != nil {
			return fmt.Errorf("keeping the crontab before changing it: %w", err)
		}
		if err := h.Crontab.Write(next); err != nil {
			return fmt.Errorf("writing the crontab: %w", err)
		}
		h.event(ctx, "takeover", fmt.Sprintf("the bash watcher's cron line is off (%d line(s); the crontab was kept in %s)", n, kept))
	}
	if err := WriteTakeover(h.File, Takeover{Since: h.now(), By: h.By}); err != nil {
		if n > 0 { // Hermes is not on, so the watcher goes back on
			if back, _ := RestoreWatcher(next, h.Group); h.Crontab.Write(back) != nil {
				return fmt.Errorf("writing the takeover file: %w (and the cron line could not be put back: do it by hand)", err)
			}
		}
		return fmt.Errorf("writing the takeover file: %w", err)
	}
	h.event(ctx, "takeover", "Hermes decides group "+h.Group+" (taken over by "+h.By+")")
	return nil
}

// HandbackProblems are the reasons a handback cannot happen now: the group is not taken over, or Hermes has something open for it.
func (h *Handover) HandbackProblems(ctx context.Context) []string {
	var p []string
	if _, on, err := ReadTakeover(h.File); err != nil {
		p = append(p, err.Error())
	} else if !on {
		p = append(p, "group "+h.Group+" is not taken over")
	}
	return append(p, h.OpenProblems(ctx)...)
}

// OpenProblems are the reasons the group is not idle for Hermes: it is promoted or a request is open or the home is down in the live state, a plan is
// running or failed, or the promoted marker is set. A handback and a drill of the group both need none.
func (h *Handover) OpenProblems(ctx context.Context) []string {
	var p []string
	if h.DB != nil {
		raw, _, err := h.DB.LoadShadow(ctx, LiveStateKey(h.Group))
		if err != nil {
			p = append(p, err.Error())
		} else if raw != nil {
			var st State
			if err := json.Unmarshal(raw, &st); err != nil {
				p = append(p, "the live state cannot be read: "+err.Error())
			} else {
				switch {
				case st.Promoted:
					p = append(p, "the group is promoted: fail it back first")
				case st.Promote != nil || st.Failback != nil:
					p = append(p, "a request is open")
				case !st.DownSince.IsZero():
					p = append(p, "the home is down by all three checks")
				}
			}
		}
		if run, err := h.DB.RunningPlan(ctx, h.Group); err != nil {
			p = append(p, err.Error())
		} else if run != nil {
			p = append(p, "plan "+run.ID+" is running")
		}
		if plans, err := h.DB.Plans(ctx, h.Group, 1); err == nil && len(plans) > 0 && plans[0].Status == state.PlanFailed {
			p = append(p, "plan "+plans[0].ID+" failed and needs a person")
		}
	}
	if h.Marker != "" {
		if _, err := os.Stat(h.Marker); err == nil {
			p = append(p, "the promoted marker is set")
		}
	}
	return p
}

// Handback switches Hermes off and the bash watcher on: it refuses unless Hermes has nothing open, waits for a live run in progress (holding the run
// lock keeps the next from starting), removes the takeover file and then puts the watcher's cron line back.
func (h *Handover) Handback(ctx context.Context) error {
	if p := h.HandbackProblems(ctx); len(p) > 0 {
		return &Refusal{p}
	}
	release, err := h.Flock(h.RunLock, h.wait())
	if err != nil {
		return &Refusal{[]string{"a live run is in progress and did not finish within " + h.wait().String() + ": " + err.Error()}}
	}
	defer release()
	if p := h.HandbackProblems(ctx); len(p) > 0 { // that run may have opened something
		return &Refusal{p}
	}
	ct, err := h.Crontab.Read()
	if err != nil {
		return fmt.Errorf("reading the crontab: %w", err)
	}
	back, n := RestoreWatcher(ct, h.Group)
	if n == 0 {
		if active, _ := WatcherLines(ct, h.Script); active == 0 {
			return &Refusal{[]string{"no cron line was commented out by the takeover (and none is active): put the watcher's line back by hand, then remove " + h.File}}
		}
	}
	taken, _, _ := ReadTakeover(h.File)
	if err := RemoveTakeover(h.File); err != nil {
		return fmt.Errorf("removing the takeover file: %w", err)
	}
	if n > 0 {
		kept, err := h.Backup("handback-"+h.Group, ct)
		if err == nil {
			err = h.Crontab.Write(back)
		}
		if err != nil { // the watcher is not back, so Hermes stays on
			if werr := WriteTakeover(h.File, taken); werr != nil {
				return fmt.Errorf("putting the cron line back: %w (and the takeover file could not be written again: group %s is decided by nobody)", err, h.Group)
			}
			return fmt.Errorf("putting the cron line back: %w (Hermes still decides group %s)", err, h.Group)
		}
		h.event(ctx, "handback", fmt.Sprintf("the bash watcher's cron line is back (%d line(s); the crontab was kept in %s)", n, kept))
	}
	h.event(ctx, "handback", "the bash watcher decides group "+h.Group+" again")
	return nil
}
