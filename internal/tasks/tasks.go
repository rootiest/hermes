// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package tasks is Hermes's maintenance framework: tasks that look at a host, build a plan of what they would change, and, only when
// allowed, apply it (docs/rollout/tasks-and-icons.md has the rules this package enforces; docs/tasks.md says how to operate it).
//
// A task never decides whether it may act. It only plans and, when asked, applies. The Runner decides: a mode per task, a kill switch,
// bounds on how much one run may remove, a timeout, isolation from panics, and a record of every run and every object in the state database.
package tasks

import (
	"context"
	"fmt"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/schedule"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Defaults for the settings every task takes (docs/manifest.md, Maintenance).
const (
	DefaultTimeout    = 10 * time.Minute
	DefaultMaxObjects = 200
	DefaultMaxGB      = 20
)

// Item is one object a plan would remove.
type Item struct {
	Kind   string // image, volume, container, build-cache, ...
	ID     string
	Reason string
	Bytes  int64
}

// Plan is what a task would do right now.
type Plan struct {
	Items []Item
	Note  string // one line for the summary (for example what was skipped on purpose)
}

// Bytes is the total the plan would free.
func (p Plan) Bytes() (n int64) {
	for _, it := range p.Items {
		n += it.Bytes
	}
	return n
}

// Outcome is what happened to one item when a plan was applied: state.ItemDone, state.ItemFailed or state.ItemSkipped (dropped when re-checked
// just before applying, for example a volume that gained a container).
type Outcome struct {
	State string
	Err   string
}

// Task is one piece of upkeep. Plan must not change anything. Apply returns one Outcome per item, in order, and must re-check each object
// immediately before acting on it. Both must stop when ctx ends: a task that ignores its context cannot be stopped and holds its slot until it returns.
type Task interface {
	Name() string
	Plan(ctx context.Context) (Plan, error)
	Apply(ctx context.Context, p Plan) ([]Outcome, error)
}

// Reporter is a task that says something after every run, dry or not, once the run is recorded (the update task's digest, hermes #278: a dry
// run sends the same digest and changes nothing). It is given the run as recorded, outcomes and all; what it does must not fail the run.
type Reporter interface {
	Report(ctx context.Context, run state.Run)
}

// Finisher is a task whose Apply must not be cut off between its steps (the update task: a service stopped halfway through its update could not be
// undone, hermes #366). When Hermes is stopped during its Apply, ctx is canceled (context.Canceled, never the timeout's DeadlineExceeded) to mean
// "stop before the next step", and the runner waits up to Grace for Apply to return before it records the run. Grace must stay inside the service
// unit's TimeoutStopSec (deploy/hermes.service), or systemd kills the process first.
type Finisher interface {
	Grace() time.Duration
}

// CatchUpper is a task on a calendar schedule that wants a slot missed while Hermes was down run at start, instead of skipped (the weekly digest:
// docs/digest.md, decision 1). It is asked once, when the scheduler first works out when the task is due: a slot between LastDone and now was missed. A zero LastDone is never caught up.
type CatchUpper interface {
	LastDone(ctx context.Context) time.Time
}

// Config is a task's settings with the defaults filled in.
type Config struct {
	Mode       string // manifest.ModeOff, ModeDryRun or ModeOn
	Schedule   schedule.Schedule
	Timeout    time.Duration
	MaxObjects int
	MaxBytes   int64
}

// ConfigFrom resolves a manifest task config. The manifest validates first, so an error here means a manifest that was not validated.
func ConfigFrom(c manifest.TaskConfig) (Config, error) {
	s, err := schedule.Parse(c.Schedule)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{Mode: c.Mode, Schedule: s, Timeout: DefaultTimeout, MaxObjects: DefaultMaxObjects, MaxBytes: DefaultMaxGB * 1e9}
	if cfg.Mode == "" {
		cfg.Mode = manifest.ModeDryRun
	}
	if c.Timeout != "" {
		if cfg.Timeout, err = time.ParseDuration(c.Timeout); err != nil {
			return Config{}, fmt.Errorf("timeout: %w", err)
		}
	}
	if c.MaxObjects > 0 {
		cfg.MaxObjects = c.MaxObjects
	}
	if c.MaxGB > 0 {
		cfg.MaxBytes = int64(c.MaxGB) * 1e9
	}
	return cfg, nil
}

// Entry is a task together with its settings on this host.
type Entry struct {
	Task Task
	Cfg  Config
}

// RunOptions say how a run was started.
type RunOptions struct {
	Apply  bool // a person asked to apply (the scheduler never sets it: it follows the task's mode)
	Large  bool // a person allows a plan beyond the bounds (the scheduler never sets it)
	Manual bool // started from the command line
}

// Errors a run can be refused with, before it starts.
var (
	ErrUnknownTask = fmt.Errorf("no such task on this host")
	ErrOff         = fmt.Errorf("the task is off on this host")
	ErrKilled      = fmt.Errorf("the kill switch is on: tasks only plan")
	ErrBusy        = fmt.Errorf("another task run is in progress")
)

// Summary of a finished run, for logs and the API.
func Summary(r state.Run) string {
	if r.Error != "" {
		return fmt.Sprintf("%s %s: %s", r.Task, r.Status, r.Error)
	}
	return fmt.Sprintf("%s %s: %s", r.Task, r.Status, r.Summary)
}

// Problemer is a task that reports its own condition as /problems lines (the status page shows each as a row and ntfy pushes it): the disk guard says
// the disk is low or that it stopped something. Lines are computed on every request, so they must be cheap.
type Problemer interface {
	Problems(ctx context.Context) []string
}
