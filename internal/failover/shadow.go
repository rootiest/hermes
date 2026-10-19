// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Shadow is the shadow decider of one group (docs/m4.md, M4c): the real checks once a minute, the policy on them, and effects that only record what
// it would do. Nothing is sent, pinned, started or stopped; the bash watcher stays in charge. Its state is its own (as if it had acted), so after a
// promotion it would have made it watches for the home coming back, and converges with the real world by "failing back" once the home is healthy.
type Shadow struct {
	Group   string
	Config  Config
	Observe func(context.Context) Obs
	DB      *state.DB
	// Marker says whether the bash watcher has the group promoted (the first backup's promoted marker); nil when this host cannot read it.
	Marker func() bool
	Now    func() time.Time
	Logf   func(string, ...any)

	lastObs    string
	lastMarker *bool
}

// EventRetention is how long the shadow's events are kept.
const EventRetention = 30 * 24 * time.Hour

func (s *Shadow) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Shadow) record(ctx context.Context, kind, detail string) {
	if err := s.DB.RecordFailoverEvent(ctx, state.FailoverEvent{Group: s.Group, At: s.now(), Kind: kind, Detail: detail}); err != nil && s.Logf != nil {
		s.Logf("shadow: group %s: recording %s: %v", s.Group, kind, err)
	}
	if kind != "log" && s.Logf != nil {
		s.Logf("shadow: group %s: %s %s", s.Group, kind, detail)
	}
}

// RunOnce is one run: the checks, the policy, the state saved.
func (s *Shadow) RunOnce(ctx context.Context) error {
	var st State
	raw, _, err := s.DB.LoadShadow(ctx, s.Group)
	if err != nil {
		return err
	}
	if raw != nil {
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("shadow state of group %s: %w", s.Group, err)
		}
	}
	o := s.Observe(ctx)
	if txt := o.String(); txt != s.lastObs {
		s.lastObs = txt
		s.record(ctx, "checks", txt)
	}
	if s.Marker != nil {
		if m := s.Marker(); s.lastMarker == nil || *s.lastMarker != m {
			s.lastMarker = &m
			s.record(ctx, "marker", map[bool]string{true: "the bash watcher has the group promoted", false: "the bash watcher has the group at home"}[m])
		}
	}
	next := Step(s.Config, st, o, s.now(), &shadowEffects{s: s, ctx: ctx})
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return s.DB.SaveShadow(ctx, s.Group, b, s.now())
}

// Run runs once a minute until ctx ends, and prunes old events once a day.
func (s *Shadow) Run(ctx context.Context) {
	failing := ""
	pruned := time.Time{}
	for {
		err := s.RunOnce(ctx)
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			if s.Logf != nil {
				s.Logf("shadow: group %s: %v", s.Group, err)
			}
		case err == nil:
			failing = ""
		}
		if s.now().Sub(pruned) > 24*time.Hour {
			pruned = s.now()
			_, _ = s.DB.PruneFailoverEvents(ctx, s.now().Add(-EventRetention))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// shadowEffects records; every request counts as delivered, no answer is ever heard (the owner answers the bash watcher's requests), and every
// promotion and failback succeeds.
type shadowEffects struct {
	s   *Shadow
	ctx context.Context
}

func (e *shadowEffects) NewID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (e *shadowEffects) Ask(a Ask) error {
	held := ""
	if a.Held {
		held = ", held"
	}
	e.s.record(e.ctx, "ask", fmt.Sprintf("would ask: %s (request %s, %d min%s)", a.Kind, a.ID, a.Mins, held))
	return nil
}

func (e *shadowEffects) Answers(string) []Answer { return nil }

func (e *shadowEffects) Promote() error {
	e.s.record(e.ctx, "promote", "would promote now")
	return nil
}

func (e *shadowEffects) Failback() error {
	e.s.record(e.ctx, "failback", "would fail back now")
	return nil
}

func (e *shadowEffects) Notify(n Note) { e.s.record(e.ctx, "notify", "would notify: "+n.Title) }

func (e *shadowEffects) Status(id, st string) {
	e.s.record(e.ctx, "status", fmt.Sprintf("would tell Home Assistant: %s %s", id, st))
}

func (e *shadowEffects) Log(msg string) { e.s.record(e.ctx, "log", msg) }
