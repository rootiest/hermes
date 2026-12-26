// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/placement"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// interruptedUpdate is an update whose pending file is still there while no update runs: a crash, a reboot or a dropped session cut it off.
type interruptedUpdate struct {
	Group   string // its failover group ("" outside the groups)
	File    string // its pending file
	Pending pendingUpdate
	Plan    *state.Plan
}

// at is where the update stopped, for a person.
func (u interruptedUpdate) at() string {
	p := u.Plan
	switch {
	case p.Status != state.PlanRunning:
		return "after its plan ended (" + p.Status + ")"
	case executor.DecodeUndoing(p.Error) != nil:
		return "while it was being undone"
	case p.Done < len(p.Steps):
		step, _, _ := strings.Cut(p.Steps[p.Done], " to /") // the archive's path is long, and the plan's id names it
		return fmt.Sprintf("at step %d of %d (%s)", p.Done+1, len(p.Steps), step)
	}
	return "after its last step"
}

// pendingPaths are the pending files of the groups' updates and of the services outside them, by group ("" for the latter).
func pendingPaths(groups []string) map[string]string {
	out := map[string]string{}
	for _, g := range groups {
		if _, err := os.Stat(pendingPath(g)); err == nil {
			out[pendingPath(g)] = g
		}
	}
	for _, f := range localPendings() {
		out[f] = ""
	}
	return out
}

// interruptedUpdates are the updates of the groups and of the services outside them that wait to be carried on, and the pending files that cannot
// be read. None while an update runs here: the pending file is then its own. A pending file whose plan never started is nothing to carry on.
func interruptedUpdates(ctx context.Context, db *state.DB, groups []string) (found []interruptedUpdate, unread []string) {
	paths := pendingPaths(groups)
	if len(paths) == 0 {
		return nil, nil
	}
	_, release, err := holdUpdates(ctx, updateLockPath(), 0)
	if err != nil {
		return nil, nil
	}
	defer release()
	var files []string
	for f := range paths {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var p pendingUpdate
		if err == nil {
			err = json.Unmarshal(b, &p)
		}
		var rec *state.Plan
		if err == nil {
			rec, err = db.GetPlan(ctx, p.ID)
		}
		switch {
		case err != nil:
			unread = append(unread, fmt.Sprintf("%s cannot be read (%s)", f, strings.Join(strings.Fields(err.Error()), " ")))
		case rec != nil:
			found = append(found, interruptedUpdate{Group: paths[f], File: f, Pending: p, Plan: rec})
		}
	}
	return found, unread
}

// sayInterrupted has a dry run name the updates its applying run carries on first, in what it prints and in its report.
func sayInterrupted(ctx context.Context, found []interruptedUpdate, stdout io.Writer) {
	for _, u := range found {
		fmt.Fprintf(stdout, "interrupted: the %s of %s (plan %s) was cut off %s: the next run that applies carries it on first\n", u.Pending.what(), labels(u.Pending.all()), u.Plan.ID, u.at())
		reportOf(ctx).interrupted(u)
	}
}

// updateProblems are this host's /problems lines about its updates: each one that was cut off and waits to be carried on, and each that needs a
// person.
func updateProblems(m *manifest.Manifest, self string, db *state.DB) func(context.Context) []string {
	groups := update.ScopeOf(m, self).GroupNames()
	return func(ctx context.Context) []string {
		var out []string
		found, unread := interruptedUpdates(ctx, db, groups)
		for _, u := range found {
			line := fmt.Sprintf("the %s of %s was cut off %s: the next hermes update carries it on (plan %s)", u.Pending.what(), labels(u.Pending.all()), u.at(), u.Plan.ID)
			if u.Plan.Status == state.PlanRunning && executor.DecodeUndoing(u.Plan.Error) != nil { // a withdrawal that fails is tried again without end
				line += "; `hermes update resolve " + cmp.Or(u.Group, u.Pending.Item.Service) + "` if that keeps failing"
			}
			out = append(out, line)
		}
		for _, f := range unread {
			out = append(out, "an update that was cut off: "+f)
		}
		return append(out, heldProblems(ctx, m, db)...)
	}
}

// carryOn carries on every update that was cut off, as an applying run does before it plans anything: each group's first, then those of the
// services outside the groups. One that does not end well does not keep the others from it, and is said by false: it may be left to try again.
func (l *localUpdate) carryOn(ctx context.Context, ready func(group string) bool, stdout, stderr io.Writer) bool {
	ctx, release, ok := holdOrSay(ctx, l.self, stderr)
	if !ok {
		return false
	}
	defer release()
	for _, g := range update.ScopeOf(l.m, l.self).GroupNames() {
		if _, err := os.Stat(pendingPath(g)); err == nil && ready(g) {
			ok = l.homeResume(ctx, g, stdout, stderr) != 1 && ok
		}
	}
	return l.resume(ctx, stdout, stderr) != 1 && ok
}

// updateResumer carries on, once Hermes has started, the updates a crash or a reboot cut off: a service stopped for its update must not stay down
// until the next scheduled run. It waits for Docker and for what the update had left at work there, for an update another process runs here, for the kill
// switch to be lifted, and before it touches a failover group for each of its backups to say that it does not serve it.
type updateResumer struct {
	l       *localUpdate
	docker  func(context.Context) error
	started time.Time
	logf    func(string, ...any)
}

// updateResumeEvery is how long after its start Hermes first looks for an update to carry on, and how long it waits to look again (a test
// shortens it).
var updateResumeEvery = time.Minute

func (r *updateResumer) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(updateResumeEvery):
		}
		if r.look(ctx) {
			return
		}
	}
}

// look carries on what can be carried on now, and says whether nothing is left to wait for.
func (r *updateResumer) look(ctx context.Context) bool {
	groups := update.ScopeOf(r.l.m, r.l.self).GroupNames()
	if len(pendingPaths(groups)) == 0 {
		return true
	}
	found, _ := interruptedUpdates(ctx, r.l.db, groups)
	if len(found) == 0 { // an update runs here, or there is nothing Hermes can carry on
		_, release, err := holdUpdates(ctx, updateLockPath(), 0)
		if err == nil {
			release()
		}
		return err == nil
	}
	if r.l.killed() || r.docker(ctx) != nil {
		return false
	}
	waits := false
	ready := func(group string) bool {
		if heard := r.heard(ctx, group); !heard {
			waits = true
			return false
		}
		return true
	}
	var out bytes.Buffer
	stop := func() bool { return ctx.Err() != nil }
	well := r.l.carryOn(withStop(context.WithoutCancel(ctx), stop), ready, &out, &out)
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line != "" {
			r.logf("update: %s", strings.TrimPrefix(line, "hermes: "))
		}
	}
	return well && !waits // one that ended, however it did, has no pending file at the next look
}

// heard says whether what this host has recorded of who serves the group is what its backups have said since Hermes started: what was recorded before a
// crash may be older than a promotion. That another host serves it needs that host's own word alone: the update is then only withdrawn, which a failback
// waits for. That none does needs every backup's. The placement is recorded after the words, so one that disagrees with them is waited for.
func (r *updateResumer) heard(ctx context.Context, group string) bool {
	words, err := r.l.db.GroupMarkers(ctx)
	if err != nil {
		return false
	}
	fresh := func(host string) (state.GroupMarker, bool) {
		w, ok := words[placement.WordKey(r.l.m, group, host)]
		return w, ok && !w.Seen.Before(r.started.Truncate(time.Second))
	}
	if owner, err := servedElsewhere(ctx, group, r.l.self, r.l.db); err != nil {
		return false
	} else if owner != "" {
		w, ok := fresh(owner)
		return ok && w.Present
	}
	for _, b := range r.l.m.FailoverGroups[group].Backups {
		if w, ok := fresh(b); !ok || w.Present {
			return false
		}
	}
	return true
}

// startUpdateResume runs the resumer in the daemon until it has nothing left to wait for. The function it returns stops it, letting the update in
// progress end first, until the given time; it is safe to call twice.
func startUpdateResume(ctx context.Context, m *manifest.Manifest, self, home string) func(until time.Time) {
	if len(pendingPaths(update.ScopeOf(m, self).GroupNames())) == 0 {
		return func(time.Time) {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("update: %v; an interrupted update waits for the next hermes update", err)
		return func(time.Time) {}
	}
	now := time.Now()
	r := &updateResumer{l: realLocalUpdate(m, self, home, db), started: now, logf: log.Printf, docker: earlierHelper(dockeract.New(dockeract.DefaultSocket), now)}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); defer db.Close(); r.run(rctx) }()
	var once sync.Once
	return func(until time.Time) {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(time.Until(until)):
				log.Printf("update: the update in progress did not end within %v; the next start carries it on", updateGrace)
			}
		})
	}
}
