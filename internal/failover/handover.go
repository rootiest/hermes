// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// The takeover (docs/rollout/failover.md, M4e): the takeover file is what makes the live decider act for a group, and the shadow only record. It was the
// hand-over from each group's bash watcher, whose cron line it switched off and `handback` put back; the bash failover is retired (2026-10-23,
// docs/rollout/bash-failover-retirement.md), so a takeover now only switches Hermes on for a group, after the checks that it can decide it.

// ErrLockBusy is a lock that somebody else holds.
var ErrLockBusy = errors.New("the lock is held")

// Handover is everything a takeover needs; the command fills it in, the tests fake it.
type Handover struct {
	Group  string
	Marker string // the group's promoted marker, absolute
	File   string // TakeoverPath
	By     string

	ReadyFile  string // ReadyPath: the live runner's sign of life
	Killed     func() bool
	Observe    func(context.Context) Obs
	PlansBuild func() error // both the promote and the failback plan build from this manifest, on this host
	// Standby is the standby readiness check (internal/standby): what means this backup cannot start the group's services. nil: none.
	Standby func(context.Context) ([]string, error)
	DB      *state.DB
	Now     func() time.Time

	// For Undo: the group's drill mode and quiesced files (DrillPath, QuiescedPath), and the live decider's run lock.
	DrillFile, QuiescedFile string
	Lock                    func() (release func(), err error)
	// Leftover says that the manifest no longer has this host decide the group: no decider here reads the takeover file, or acts on the group.
	Leftover bool
}

func (h *Handover) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

// Refusal is why a takeover, or its undo, did not happen: nothing was changed.
type Refusal struct{ Reasons []string }

func (r *Refusal) Error() string { return "refused: " + strings.Join(r.Reasons, "; ") }

func (h *Handover) event(ctx context.Context, kind, detail string) {
	if h.DB != nil {
		_ = h.DB.RecordFailoverEvent(ctx, state.FailoverEvent{Group: h.Group, At: h.now(), Kind: kind, Detail: detail})
	}
}

// TakeoverProblems are the reasons a takeover cannot happen now (the command's --check, and the takeover itself); none means it can.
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
			p = append(p, "the live decider of group "+h.Group+" is not running here (Hermes needs its host key, notifications and a lending window): nothing would decide")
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
	if h.Marker != "" {
		if _, err := os.Stat(h.Marker); err == nil {
			p = append(p, "the promoted marker is set")
		}
	}
	return p
}

// Takeover switches Hermes on for the group: it refuses (changing nothing) unless the checks pass, then writes the takeover file.
func (h *Handover) Takeover(ctx context.Context) error {
	if p := h.TakeoverProblems(ctx); len(p) > 0 {
		return &Refusal{p}
	}
	if err := WriteTakeover(h.File, Takeover{Since: h.now(), By: h.By}); err != nil {
		return fmt.Errorf("writing the takeover file: %w", err)
	}
	h.event(ctx, "takeover", "Hermes decides group "+h.Group+" (taken over by "+h.By+")")
	return nil
}

// UndoProblems are the reasons the takeover cannot be undone now: as a takeover, it is for a group that is at home with nothing open, since what the
// live decider has begun (a promotion, a request, an outage it counts, a drill, a home it is to start again) nobody else here would end.
func (h *Handover) UndoProblems(ctx context.Context) []string {
	var p []string
	if _, on, err := ReadTakeover(h.File); err != nil {
		p = append(p, err.Error())
	} else if !on {
		return []string{"group " + h.Group + " is not taken over here"}
	}
	if h.Killed != nil && h.Killed() {
		p = append(p, "the kill switch is set")
	}
	if h.Leftover {
		if run, err := h.DB.RunningPlan(ctx, h.Group); err != nil {
			p = append(p, err.Error())
		} else if run != nil {
			p = append(p, "plan "+run.ID+" is running")
		}
		return p
	}
	p = append(p, h.OpenProblems(ctx)...)
	if m, on, err := ReadDrill(h.DrillFile); err != nil {
		p = append(p, err.Error())
	} else if on && h.now().Before(m.Until) {
		p = append(p, "drill mode is on (hermes failover drill end "+h.Group+")")
	}
	if _, on, err := ReadQuiesced(h.QuiescedFile); err != nil {
		p = append(p, err.Error())
	} else if on {
		p = append(p, "the home's services were stopped, and the live decider is still to start them again")
	}
	return p
}

// Undo ends Hermes's deciding of the group on this host: it refuses (changing nothing) unless the group is idle, then removes the takeover file. It holds
// the live decider's run lock meanwhile, so that no run begins anything between the checks and the removal.
func (h *Handover) Undo(ctx context.Context) error {
	if h.Lock != nil {
		release, err := h.Lock()
		if errors.Is(err, ErrLockBusy) {
			return &Refusal{[]string{"a run of the live decider is in progress: try again when it has ended"}}
		}
		if err != nil {
			return err
		}
		defer release()
	}
	if p := h.UndoProblems(ctx); len(p) > 0 {
		return &Refusal{p}
	}
	if err := RemoveTakeover(h.File); err != nil {
		return fmt.Errorf("removing the takeover file: %w", err)
	}
	h.event(ctx, "takeover", "Hermes no longer decides group "+h.Group+" here (the takeover was undone by "+h.By+")")
	return nil
}

// OpenProblems are the reasons the group is not idle for Hermes: it is promoted or a request is open or the home is down in the live state, a plan is
// running or failed, or the promoted marker is set. A drill of the group, a sync of its standby and the undo of its takeover all need none.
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
