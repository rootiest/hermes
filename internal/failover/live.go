// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Takeover is the record that Hermes, not the bash watcher, decides a group (docs/m4.md, M4e): a file in Hermes's data directory, written by
// `hermes failover takeover` on the group's decider once the watcher's cron line is off, and removed by `handback` before the line is put back.
// While it is there the live runner judges the group and the shadow does not; while it is not, the live runner does nothing at all.
type Takeover struct {
	Since time.Time `json:"since"`
	By    string    `json:"by"`
}

// TakeoverPath is the takeover file of a group.
func TakeoverPath(dataDir, group string) string {
	return filepath.Join(dataDir, "takeover-"+group+".json")
}

// ReadTakeover reads a group's takeover file; the bool is whether the group is taken over.
func ReadTakeover(path string) (Takeover, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Takeover{}, false, nil
	}
	if err != nil {
		return Takeover{}, false, err
	}
	var t Takeover
	if err := json.Unmarshal(b, &t); err != nil {
		return Takeover{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return t, true, nil
}

// WriteTakeover writes a group's takeover file (atomically: a restart never reads half of it).
func WriteTakeover(path string, t Takeover) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadyPath is the file a live runner touches each run.
func ReadyPath(dataDir, group string) string { return filepath.Join(dataDir, "live-"+group+".ready") }

// LiveStateKey is where the live decider keeps its policy state: the shadow's is under the group's name, and its state is "as if it had acted",
// so the live decider starts from nothing instead.
func LiveStateKey(group string) string { return group + "@live" }

// Live is the decider of a group that has been taken over from its bash watcher: the policy on the real checks, with real effects and no markings
// (docs/m4.md, M4e). It differs from a Drill only in where its checks come from, and that its requests and notices are the real ones.
type Live struct {
	Group   string
	Config  Config
	Observe func(context.Context) Obs
	File    string // TakeoverPath
	DB      *state.DB
	Do      Actions
	// Marker says whether the group's promoted marker is set (this host is the group's first backup); nil when it cannot read it.
	Marker func() bool
	// Lock takes the run lock (a handback holds it to wait for a run in progress, and to keep the next from starting); ErrLockBusy when it is held,
	// and the run is then skipped. nil: no lock.
	Lock func() (release func(), err error)
	// ReadyFile is touched by every run, taken over or not: `hermes failover takeover` reads it as the proof that this runner is there to take over
	// (a host without its key, notifications or lending window has none, and a takeover would leave the group with no decider).
	ReadyFile string
	Now       func() time.Time
	Logf      func(string, ...any)

	lastObs    string
	lastMarker *bool
	wasLive    bool
}

func (l *Live) now() time.Time {
	if l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

func (l *Live) record(ctx context.Context, kind, detail string) {
	if err := l.DB.RecordFailoverEvent(ctx, state.FailoverEvent{Group: l.Group, At: l.now(), Kind: kind, Detail: detail}); err != nil && l.Logf != nil {
		l.Logf("live: group %s: recording %s: %v", l.Group, kind, err)
	}
	if kind != "log" && l.Logf != nil {
		l.Logf("live: group %s: %s %s", l.Group, kind, detail)
	}
}

// RunOnce is one run: the takeover read, the checks, the policy, the state saved. A group that is not taken over is not judged.
func (l *Live) RunOnce(ctx context.Context) error {
	if l.Lock != nil {
		release, err := l.Lock()
		if errors.Is(err, ErrLockBusy) {
			return nil
		}
		if err != nil {
			return err
		}
		defer release()
	}
	if l.ReadyFile != "" {
		_ = os.WriteFile(l.ReadyFile, []byte(l.now().Format(time.RFC3339)), 0o600)
	}
	tk, on, err := ReadTakeover(l.File)
	if err != nil {
		return err
	}
	if !on {
		l.wasLive, l.lastObs, l.lastMarker = false, "", nil
		return nil
	}
	if !l.wasLive {
		l.wasLive = true
		l.record(ctx, "live", fmt.Sprintf("Hermes decides group %s (taken over by %s since %s UTC)", l.Group, tk.By, tk.Since.UTC().Format("2006-01-02 15:04")))
	}
	var st State
	raw, updated, err := l.DB.LoadShadow(ctx, LiveStateKey(l.Group))
	if err != nil {
		return err
	}
	// a state older than this takeover is from an earlier one (a handback in between): the group starts from nothing, with its home at home
	if raw != nil && !updated.Before(tk.Since) {
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("live state of group %s: %w", l.Group, err)
		}
	}
	o := l.Observe(ctx)
	if txt := o.String(); txt != l.lastObs {
		l.lastObs = txt
		l.record(ctx, "checks", txt)
	}
	if l.Marker != nil {
		if m := l.Marker(); l.lastMarker == nil || *l.lastMarker != m {
			l.lastMarker = &m
			l.record(ctx, "marker", map[bool]string{true: "the group's promoted marker is set", false: "the group's promoted marker is not set"}[m])
		}
	}
	next := Step(l.Config, st, o, l.now(), &liveEffects{l: l, ctx: ctx})
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return l.DB.SaveShadow(ctx, LiveStateKey(l.Group), b, l.now())
}

// LiveEvery is how often the live decider runs: once a minute, as the bash watchers did and the shadow does (the policy counts runs for the blind
// check).
const LiveEvery = time.Minute

// Run runs every LiveEvery until ctx ends.
func (l *Live) Run(ctx context.Context) {
	failing := ""
	for {
		err := l.RunOnce(ctx)
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			if l.Logf != nil {
				l.Logf("live: group %s: %v", l.Group, err)
			}
		case err == nil:
			failing = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(LiveEvery):
		}
	}
}

// liveEffects are a live decider's effects: real.
type liveEffects struct {
	l   *Live
	ctx context.Context
}

func (e *liveEffects) NewID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (e *liveEffects) Ask(a Ask) error {
	err := e.l.Do.Ask(a)
	detail := fmt.Sprintf("asked: %s (request %s, %d min)", a.Kind, a.ID, a.Mins)
	if err != nil {
		detail += ", not delivered: " + err.Error()
	}
	e.l.record(e.ctx, "ask", detail)
	return err
}

func (e *liveEffects) Answers(id string) []Answer { return e.l.Do.Answers(id) }

func (e *liveEffects) Promote() error { return e.act(KindPromote, e.l.Do.Promote) }

func (e *liveEffects) Failback() error { return e.act(KindFailback, e.l.Do.Failback) }

func (e *liveEffects) act(kind Kind, do func(context.Context) error) error {
	e.l.record(e.ctx, string(kind), "running the "+string(kind)+" plan")
	if err := do(e.ctx); err != nil {
		e.l.record(e.ctx, string(kind), "the "+string(kind)+" plan failed: "+err.Error())
		return err
	}
	e.l.record(e.ctx, string(kind), "the "+string(kind)+" plan is done")
	return nil
}

func (e *liveEffects) Notify(n Note) {
	e.l.Do.Notify(n)
	e.l.record(e.ctx, "notify", n.Title)
}

func (e *liveEffects) Status(id, st string) {
	e.l.Do.Status(id, st)
	e.l.record(e.ctx, "status", id+" "+st)
}

func (e *liveEffects) Log(msg string) { e.l.record(e.ctx, "log", msg) }

// RemoveTakeover removes a group's takeover file (a handback); a group that is not taken over is already as it should be.
func RemoveTakeover(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
