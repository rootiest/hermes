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
	"runtime/debug"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// DrillFor is how long drill mode lasts unless it is ended sooner: like the bash watchers' drill.env, it expires on its own, so a forgotten
// drill cannot leave a group judged on made-up checks.
const DrillFor = 60 * time.Minute

// DrillMode is drill mode for a drill group (docs/m4.md, M4d E4e), written on its decider by `hermes failover drill`: what the checks see of the
// home, and until when.
type DrillMode struct {
	Home  string    `json:"home"` // DrillDown: the three checks see the home as down; DrillUp: as healthy
	Until time.Time `json:"until"`
}

// What a drill's checks see of the home.
const (
	DrillDown = "down"
	DrillUp   = "up"
)

// DrillPath is the drill mode file of a group, in Hermes's data directory.
func DrillPath(dataDir, group string) string { return filepath.Join(dataDir, "drill-"+group+".json") }

// ReadDrill reads a drill mode file; false when there is none.
func ReadDrill(path string) (DrillMode, bool, error) {
	var d DrillMode
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return d, false, nil
	}
	if err != nil {
		return d, false, err
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, false, fmt.Errorf("%s: %w", path, err)
	}
	if d.Home != DrillDown && d.Home != DrillUp {
		return d, false, fmt.Errorf("%s: home must be %q or %q, got %q", path, DrillDown, DrillUp, d.Home)
	}
	return d, true, nil
}

// WriteDrill writes a drill mode file (mode 0600, by a rename, so the runner never reads half of it).
func WriteDrill(path string, d DrillMode) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Actions are what a drill or a live decider does for real: the requests with their buttons, the answers pressed, the plans, the notes and the statuses.
type Actions struct {
	Ask      func(Ask) error
	Answers  func(id string) []Answer
	Promote  func(ctx context.Context) error
	Failback func(ctx context.Context) error
	Notify   func(Note)
	Status   func(id, status string)
	// Unquiesce has the home start its services again after a drill stopped them, by the request ref (a live decider's; nil for a drill group).
	Unquiesce func(ctx context.Context, ref string) error
}

// Drill is the live decider of a drill group (docs/m4.md, M4d E4e): the policy on the checks drill mode makes up, with real effects. Outside
// drill mode it does nothing at all. Its state and events are kept like the shadow's, under the group's name (a drill group has no shadow).
type Drill struct {
	Group  string
	Config Config
	File   string // DrillPath
	DB     *state.DB
	Do     Actions
	Now    func() time.Time
	Logf   func(string, ...any)

	lastMode string
}

func (d *Drill) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *Drill) record(ctx context.Context, kind, detail string) {
	if err := d.DB.RecordFailoverEvent(ctx, state.FailoverEvent{Group: d.Group, At: d.now(), Kind: kind, Detail: detail}); err != nil && d.Logf != nil {
		d.Logf("drill: group %s: recording %s: %v", d.Group, kind, err)
	}
	if kind != "log" && d.Logf != nil {
		d.Logf("drill: group %s: %s %s", d.Group, kind, detail)
	}
}

// RunOnce is one run: drill mode read, the made-up checks, the policy, the state saved. Without drill mode, or once it has expired (the file is
// then removed), nothing is judged.
func (d *Drill) RunOnce(ctx context.Context) error {
	mode, on, err := ReadDrill(d.File)
	if err != nil {
		return err
	}
	if on && !d.now().Before(mode.Until) {
		_ = os.Remove(d.File)
		d.record(ctx, "drill", "drill mode expired: nothing is judged until the next drill")
		on = false
	}
	if !on {
		d.lastMode = ""
		return nil
	}
	if mode.Home != d.lastMode {
		d.lastMode = mode.Home
		d.record(ctx, "drill", fmt.Sprintf("drill mode: the checks see the home as %s (until %s UTC)", mode.Home, mode.Until.UTC().Format("15:04")))
	}
	o := Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}
	if mode.Home == DrillDown {
		o = Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}
	}
	var st State
	raw, _, err := d.DB.LoadShadow(ctx, d.Group)
	if err != nil {
		return err
	}
	if raw != nil {
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("drill state of group %s: %w", d.Group, err)
		}
	}
	next := Step(d.Config, st, o, d.now(), &drillEffects{d: d, ctx: ctx})
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return d.DB.SaveShadow(ctx, d.Group, b, d.now())
}

// DrillEvery is how often a drill runs: often enough that a press acts within half a minute.
const DrillEvery = 30 * time.Second

// runSafely is RunOnce with a panic turned into an error, as the live decider's.
func (d *Drill) runSafely(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("a panic in the drill runner (it is tried again next run): %v\n%s", r, debug.Stack())
		}
	}()
	return d.RunOnce(ctx)
}

// Run runs every DrillEvery until ctx ends.
func (d *Drill) Run(ctx context.Context) {
	failing := ""
	for {
		err := d.runSafely(ctx)
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			if d.Logf != nil {
				d.Logf("drill: group %s: %v", d.Group, err)
			}
		case err == nil:
			failing = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(DrillEvery):
		}
	}
}

// drillTitle marks what a drill sends, so it is never taken for a real failover.
func drillTitle(t string) string {
	if strings.HasPrefix(t, "DRILL: ") {
		return t
	}
	return "DRILL: " + t
}

// drillEffects are a drill's effects: real, and marked as a drill.
type drillEffects struct {
	d   *Drill
	ctx context.Context
}

// NewID starts with "drill-", like the ids of `hermes failover ask --drill`.
func (e *drillEffects) NewID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "drill-" + hex.EncodeToString(b)
}

func (e *drillEffects) Ask(a Ask) error {
	a.Title = drillTitle(a.Title)
	err := e.d.Do.Ask(a)
	detail := fmt.Sprintf("asked: %s (request %s, %d min)", a.Kind, a.ID, a.Mins)
	if err != nil {
		detail += ", not delivered: " + err.Error()
	}
	e.d.record(e.ctx, "ask", detail)
	return err
}

func (e *drillEffects) Answers(id string) []Answer { return e.d.Do.Answers(id) }

func (e *drillEffects) Promote() error { return e.act(KindPromote, e.d.Do.Promote) }

func (e *drillEffects) Failback() error { return e.act(KindFailback, e.d.Do.Failback) }

func (e *drillEffects) act(kind Kind, do func(context.Context) error) error {
	e.d.record(e.ctx, string(kind), "running the "+string(kind)+" plan")
	if err := do(e.ctx); err != nil {
		e.d.record(e.ctx, string(kind), "the "+string(kind)+" plan failed: "+err.Error())
		return err
	}
	e.d.record(e.ctx, string(kind), "the "+string(kind)+" plan is done")
	return nil
}

func (e *drillEffects) Notify(n Note) {
	n.Title = drillTitle(n.Title)
	e.d.Do.Notify(n)
	e.d.record(e.ctx, "notify", n.Title)
}

func (e *drillEffects) Status(id, st string) {
	e.d.Do.Status(id, st)
	e.d.record(e.ctx, "status", id+" "+st)
}

func (e *drillEffects) Log(msg string) { e.d.record(e.ctx, "log", msg) }
