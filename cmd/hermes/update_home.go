// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/forge"
	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/registry"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// pendingUpdate is the service an --apply is updating, kept beside the state database from before its plan starts until it ends, so that an
// interrupted update is resumed as it was planned (the plan's steps name the images; planned again, they would name others).
type pendingUpdate struct {
	ID   string          `json:"id"`
	Item update.HomeItem `json:"item"`
	// Items are every image of the project the plan updates (update.Batches), Item among them; a file written before hermes #284 has Item alone.
	Items []update.HomeItem `json:"items,omitempty"`
	// Of is the update that ID, the rollback of a live pair's copy, takes back ("" for an update).
	Of string `json:"of,omitempty"`
}

// what names the plan for a person.
func (p pendingUpdate) what() string {
	if p.Of != "" {
		return "rollback"
	}
	return "update"
}

// save writes the pending file, before the plan starts.
func (p pendingUpdate) save(path string) error {
	b, _ := json.Marshal(p)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// pendingOf is the pending update of a batch of one project's images.
func pendingOf(id string, items []update.HomeItem) pendingUpdate {
	return pendingUpdate{ID: id, Item: items[0], Items: items}
}

// all are the images the plan updates.
func (p pendingUpdate) all() []update.HomeItem {
	if len(p.Items) > 0 {
		return p.Items
	}
	return []update.HomeItem{p.Item}
}

func pendingPath(group string) string { return filepath.Join(dataDir(), "update-"+group+".json") }

// updateHome is `hermes update services --home <group>` on the group's home: what the registry has for its services now, and with --apply the
// update of each, one at a time (docs/rollout/failover.md, "Updating the home").
func updateHome(m *manifest.Manifest, group, self, statePath string, only []string, apply, asJSON bool, stdout, stderr io.Writer) int {
	db, err := state.Open(statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	return exitOf(updateHomeDB(context.Background(), m, group, self, db, only, apply, asJSON, stdout, stderr))
}

// updateHomeDB is the home's update on an open state database (`hermes update all`'s, and the update task's in the daemon: no second handle on
// the file). ctx may carry the report the run fills (withReport). Its code is codeGoOn when a run of every service may go on with the others.
func updateHomeDB(ctx context.Context, m *manifest.Manifest, group, self string, db *state.DB, only []string, apply, asJSON bool, stdout, stderr io.Writer) int {
	g := m.FailoverGroups[group]
	switch {
	case g.Drill:
		fmt.Fprintf(stderr, "hermes: group %s is a drill group: it has no services to update\n", group)
		return 1
	case g.Home != self:
		fmt.Fprintf(stderr, "hermes: %s is not group %s's home: run this on %s\n", self, group, g.Home)
		return 1
	}
	home, _ := os.UserHomeDir()
	h := newHomeRun(ctx, m, group, self, db)
	u, runner, record := h.updater, h.runner, h.record
	code := 0
	if apply {
		held, release, ok := holdOrSay(ctx, "group "+group, stderr)
		if !ok {
			return 1
		}
		defer release()
		ctx = held
		// an update a crash interrupted is carried on first, as it was planned
		if code = h.resume(ctx, stdout, stderr); code == 1 || (len(only) > 0 && code != 0) { // a version just rolled back is not tried again at once
			return code
		}
		if problems := homeProblems(ctx, group, self, db); len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintf(stderr, "hermes: group %s: not now: %s\n", group, p)
				reportOf(ctx).note(fmt.Sprintf("group %s: not now: %s", group, p))
			}
			if len(problems) == 1 && failedPlan(ctx, db, group) != nil {
				return codeGoOn // it waits for a person: what is not of the group does not
			}
			return 1
		}
		// a backup that did not follow an earlier update is asked again, before the plan asks it whether it could follow the next move
		if c := refollow(ctx, m, group, self, db, only, record, stdout, stderr); c != 0 {
			code = c
		}
	}
	plan, err := groupPlan(ctx, m, group, self, home, only)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if len(only) == 0 {
		holdRejected(ctx, db, &plan)
	}
	reportOf(ctx).plan(plan)
	if asJSON && !apply {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(plan)
		return 0
	}
	printHomePlan(stdout, plan)
	if !apply {
		var ours []interruptedUpdate
		found, _ := interruptedUpdates(ctx, db, []string{group})
		for _, u := range found {
			if u.Group == group {
				ours = append(ours, u)
			}
		}
		sayInterrupted(ctx, ours, stdout)
		sayUnfollowed(ctx, db, group, stdout)
		if n := plan.Count(update.HomeUpdate); n > 0 {
			fmt.Fprintf(stdout, "Nothing was changed: `hermes update services --home --apply %s` updates %d, one at a time.\n", group, n)
		} else {
			fmt.Fprintln(stdout, "Nothing was changed.")
		}
		return 0
	}
	if plan.Count(update.HomeUpdate) == 0 {
		fmt.Fprintln(stdout, "Nothing to update.")
		return code
	}
	win := &updateWindow{path: defaultMaintenancePath(), reason: updateWindowReason("group " + group)}
	defer win.close()
	for _, items := range update.Batches(plan.Items) {
		if stopBefore(ctx, items[0].Service+" (group "+group+")", stderr) {
			return 1
		}
		// planning and the updates before this one take minutes: the group may have moved, or this home been cut off, since the checks above
		if problems := homeProblems(ctx, group, self, db); len(problems) > 0 {
			why := "not now: " + strings.Join(problems, "; ")
			fmt.Fprintf(stderr, "hermes: group %s: %s: %s\n", group, labels(items), why)
			for _, it := range items {
				reportOf(ctx).outcome(group, it, updRefused, why)
			}
			return 1
		}
		win.cover(u.BudgetAll(items, len(g.Backups) > 0))
		id := "update-" + group + "-" + items[0].Service + "-" + time.Now().UTC().Format("20060102T150405")
		switch c := runUpdate1(ctx, m, group, self, u, runner, record, pendingOf(id, items), stdout, stderr); c {
		case 0:
		case codeGoOn:
			code = c
		default:
			return c
		}
	}
	if code != 0 {
		return code
	}
	fmt.Fprintf(stdout, "group %s: every update is done and %s follow.\n", group, strings.Join(g.Backups, " and "))
	return 0
}

// homeRun is what the updates of a group on its home are made with.
type homeRun struct {
	m           *manifest.Manifest
	group, self string
	updater     update.Updater
	runner      *executor.Runner
	record      func(string)
}

func newHomeRun(ctx context.Context, m *manifest.Manifest, group, self string, db *state.DB) homeRun {
	home, _ := os.UserHomeDir()
	return homeRun{m: m, group: group, self: self, updater: homeUpdater(m, group, self, home),
		runner: &executor.Runner{DB: db, KillSwitch: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }},
		record: func(detail string) {
			_ = db.RecordFailoverEvent(context.WithoutCancel(ctx), state.FailoverEvent{Group: group, At: time.Now().UTC(), Kind: "update", Detail: detail})
		}}
}

func (h homeRun) resume(ctx context.Context, stdout, stderr io.Writer) int {
	return resumeUpdate(ctx, h.m, h.group, h.self, h.updater, h.runner, h.record, stdout, stderr)
}

// resumeUpdate carries on an update that was interrupted (its record says running), or forgets one that ended. While another host serves the
// group it ends the update instead (update.Updater.WithdrawPlan), wherever it was cut off, in its rollback too: carried on, it would start the home's
// copies beside the ones that serve, and left running, its plan would hold up the failback.
func resumeUpdate(ctx context.Context, m *manifest.Manifest, group, self string, u update.Updater, runner *executor.Runner, record func(string), stdout, stderr io.Writer) int {
	b, err := os.ReadFile(pendingPath(group))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	var p pendingUpdate
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s cannot be read (%v): look at it, and remove it once nothing is half-updated\n", pendingPath(group), err)
		return 1
	}
	rec, err := runner.DB.GetPlan(ctx, p.ID)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	} else if rec == nil {
		_ = os.Remove(pendingPath(group)) // its plan never started: it is planned afresh, after the checks
		return 0
	}
	if rec.Status == state.PlanFailed {
		// a plan of the group since then (a failback) began on what a person made of it, or replaced it: this one is history, not to be undone over it
		if last, err := runner.DB.Plans(ctx, group, 1); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		} else if len(last) > 0 && last[0].ID != p.ID {
			_ = os.Remove(pendingPath(group))
			return 0
		}
	}
	owner, err := servedElsewhere(ctx, group, self, runner.DB)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "hermes: who serves group %s: %v\n", group, err)
		return 1
	case owner != "" && (rec.Status == state.PlanFailed || (rec.Status == state.PlanRunning && rec.Done < len(rec.Steps))):
		if runner.KillSwitch != nil && runner.KillSwitch() {
			return 0 // nothing changes under it: the checks after this say so
		}
		why := fmt.Sprintf("it was interrupted, and %s serves group %s now", owner, group)
		res, err := runner.Withdraw(ctx, u.WithdrawPlan(*rec, p.all()), why)
		switch {
		case errors.Is(err, executor.ErrChanged):
			err = endChanged(ctx, runner.DB, pendingPath(group), p, *rec, record, err)
		case err == nil && res.Status != state.PlanUndone:
			err = res.Err
		}
		if err != nil {
			fmt.Fprintf(stderr, "hermes: ending the update of %s (%s): %v\n", labels(p.all()), why, err)
			return 1
		}
		rejectVersion(ctx, runner.DB, p.ID, p.all(), res, time.Now()) // when it was the new version that failed
		_ = os.Remove(pendingPath(group))
		kept := ""
		if moved := u.MovedAside(p.ID, p.all()); len(moved) > 0 {
			kept = "; its data is the data from before the update, and what was there is in " + strings.Join(moved, ", ")
		}
		record(fmt.Sprintf("the update of %s was ended without starting anything here: %s%s", labels(p.all()), why, kept))
		fmt.Fprintf(stdout, "ended the update of %s without starting anything here: %s (plan %s)\n", labels(p.all()), why, p.ID)
		for _, it := range p.all() {
			reportOf(ctx).outcome(group, it, updRefused, "ended without starting anything here: "+why)
		}
		return 0
	case owner != "" && rec.Status != state.PlanRunning:
		return 0 // it ended; what is left of it waits until the group is home again
	} // one that committed is only recorded as done
	if stopBefore(ctx, "the interrupted update of "+labels(p.all())+" (group "+group+")", stderr) {
		return 1
	}
	fmt.Fprintf(stdout, "carrying on the update of %s that was interrupted (plan %s)\n", labels(p.all()), p.ID)
	return runUpdate1(ctx, m, group, self, u, runner, record, p, stdout, stderr)
}

// runUpdate1 updates the images of one service's project and, when they are healthy, has the standby follow each. A non-zero code stops the run,
// but for codeGoOn: it was rolled back, and runs as before.
func runUpdate1(ctx context.Context, m *manifest.Manifest, group, self string, u update.Updater, runner *executor.Runner, record func(string), p pendingUpdate, stdout, stderr io.Writer) int {
	switch applyOne(ctx, u, runner, record, pendingPath(group), p, stdout, stderr) {
	case updApplied:
	case updRolledBack:
		return codeGoOn
	default:
		return 1
	}
	backups := m.FailoverGroups[group].Backups
	for _, it := range p.all() { // before any is asked: a crash meanwhile must not lose that they have to follow
		if err := noteUnfollowed(ctx, runner.DB, group, it, backups); err != nil {
			fmt.Fprintf(stderr, "hermes: %s: a backup that does not follow now is not asked again: %v\n", itemLabel(it), err)
		}
	}
	code := 0
	for _, it := range p.all() {
		if c := follow1(ctx, m, group, self, it, backups, runner.DB, record, stdout, stderr); c != 0 {
			code = c // every image is still followed: a backup left behind on one would promote it old
		}
	}
	return code
}

// follow1 has these backups of the group follow the update of one image, and keeps which of them did not (noteUnfollowed).
func follow1(ctx context.Context, m *manifest.Manifest, group, self string, it update.HomeItem, backups []string, db *state.DB, record func(string), stdout, stderr io.Writer) int {
	img, err := updatedImage(ctx, it)
	if err != nil {
		// the backups then follow the home's catalog alone, which may still list the old image: the check of each answer below says so
		fmt.Fprintf(stderr, "hermes: %s: the image it runs now could not be read (%v): the backups follow what %s's catalog lists\n", it.Service, err, self)
	}
	ask := func(ctx context.Context, backup string, img *api.SyncImage) (update.Plan, bool, error) {
		return askBackup(ctx, m, self, backup, group, img, moveOf(it))
	}
	var behind []string
	for _, b := range backups {
		if followUpdate(ctx, []string{b}, group, self, it, img, ask, record, stdout, stderr) != 0 {
			behind = append(behind, b)
		}
	}
	if err := noteUnfollowed(ctx, db, group, it, behind); err != nil {
		fmt.Fprintf(stderr, "hermes: %s: %v\n", itemLabel(it), err)
	}
	code := 0
	if len(behind) > 0 {
		code = 1
		reportOf(ctx).notFollowed(it.Service, "updated on "+self+", but a backup did not follow: `hermes update services --sync-standby "+group+"` there")
	}
	return code
}

// applyOne runs the update of one service's images as it was planned (p, kept in pending until its plan ends, so that a crash carries it on) and
// says how it ended: updApplied when the new versions are healthy (the commit), else, each said on stderr, updRolledBack, updFailed or updRefused.
// Once started it runs to its end, whatever ctx says: cut off in the middle, its rollback would be cut off too and leave the service down.
func applyOne(ctx context.Context, u update.Updater, runner *executor.Runner, record func(string), pending string, p pendingUpdate, stdout, stderr io.Writer) string {
	ctx = context.WithoutCancel(ctx)
	items := p.all()
	if err := p.save(pending); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return updRefused
	}
	var paths []string
	for _, it := range items {
		if it.To != "" {
			fmt.Fprintf(stdout, "updating %s: %s -> %s (%s moves to %s)\n", itemLabel(it), orDash(it.Current), it.Candidate, it.File, it.To)
		} else {
			fmt.Fprintf(stdout, "updating %s: %s -> %s\n", itemLabel(it), update.Short(it.OldID), it.From)
		}
		for _, d := range it.Paths {
			if !slices.Contains(paths, d) {
				paths = append(paths, d)
			}
		}
	}
	if len(items) > 1 {
		fmt.Fprintf(stdout, "  together, in one plan: one stop, one archive, one rollback for all %d\n", len(items))
	}
	if len(paths) > 0 {
		fmt.Fprintf(stdout, "  archives %s\n", strings.Join(paths, ", "))
	}
	// the data from before, as the events name it: the archive exists only when there was data to archive
	before := "there was no data to keep"
	if len(paths) > 0 {
		before = "its data from before: " + u.Archive(p.ID)
	}
	for _, l := range notKept(items) {
		fmt.Fprintf(stdout, "  keeps no copy of %s: a rollback could not put it back\n", l.paths)
		before += "; no copy was kept of " + l.paths
	}
	res, err := runner.Run(ctx, u.PlanForAll(p.ID, items))
	if err != nil {
		end := updFailed
		rec, _ := runner.DB.GetPlan(ctx, p.ID)
		switch {
		case rec == nil:
			_ = os.Remove(pending) // refused before it started (the kill switch, a receive running): nothing to carry on
			end = updRefused
		case errors.Is(err, executor.ErrChanged):
			err = endChanged(ctx, runner.DB, pending, p, *rec, record, err)
		}
		for _, it := range items {
			reportOf(ctx).outcome(u.Group, it, end, err.Error())
		}
		fmt.Fprintf(stderr, "hermes: %s: %v\n", labels(items), err)
		return end
	}
	if res.Status == state.PlanRunning {
		// its steps could not be recorded: what was done is not known to the record, so it stays pending, to be carried on from there
		for _, it := range items {
			reportOf(ctx).outcome(u.Group, it, updFailed, fmt.Sprintf("cut off (plan %s): %v", p.ID, res.Err))
		}
		fmt.Fprintf(stderr, "hermes: the update of %s was cut off (%v): the next hermes update carries it on (plan %s)\n", labels(items), res.Err, p.ID)
		return updFailed
	}
	var down error
	if res.Status == state.PlanUndone {
		rejectVersion(ctx, runner.DB, p.ID, items, res, time.Now()) // before the check, which may take minutes: a crash in it must not lose it
		// started again is not yet serving again; the update stays pending meanwhile, so that a crash during the check leaves it to be told
		down = u.BackAsBefore(ctx, items)
	}
	_ = os.Remove(pending)
	switch res.Status {
	case state.PlanDone:
		for _, it := range items {
			if it.To != "" {
				record(fmt.Sprintf("updated %s from %s to %s: %s now names %s (was %s; the file from before: %s; %s)", itemLabel(it), orDash(it.Current),
					it.Candidate, it.File, it.To, update.Short(it.OldID), u.ComposeBackup(p.ID, it.File), before))
			} else {
				record(fmt.Sprintf("updated %s to %s (was %s; %s)", itemLabel(it), it.From, update.Short(it.OldID), before))
			}
			fmt.Fprintf(stdout, "%s is healthy on %s\n", itemLabel(it), it.From)
			reportOf(ctx).outcome(u.Group, it, updApplied, "")
		}
		pruneArchives(ctx, u, runner, p.ID, items, stdout, stderr)
		return updApplied
	case state.PlanUndone:
		for _, it := range items {
			if down != nil {
				record(fmt.Sprintf("the update of %s to %s was rolled back, but it is not back as it was and needs a person (%v): %v", itemLabel(it), it.From, down, res.Err))
				reportOf(ctx).outcome(u.Group, it, updFailed, fmt.Sprintf("rolled back, but it is not back as it was (%v): %v", down, res.Err))
				continue
			}
			record(fmt.Sprintf("the update of %s to %s was rolled back: %v", itemLabel(it), it.From, res.Err))
			reportOf(ctx).outcome(u.Group, it, updRolledBack, fmt.Sprint(res.Err))
		}
		var old []string
		for _, it := range items {
			old = append(old, update.Short(it.OldID))
		}
		data := ""
		if moved := u.MovedAside(p.ID, items); len(moved) > 0 {
			data = "; its data is the data from before the update, and what the new version wrote is in " + strings.Join(moved, ", ")
		}
		if down != nil {
			fmt.Fprintf(stderr, "hermes: the update of %s was rolled back (%v), but it is not back as it was (%v): look at %s (plan %s)%s\n",
				labels(items), res.Err, down, items[0].Service, p.ID, data)
		} else {
			fmt.Fprintf(stderr, "hermes: the update of %s was rolled back (%v): it runs %s again%s\n", labels(items), res.Err, strings.Join(old, ", "), data)
		}
		for _, it := range items {
			if it.To != "" {
				fmt.Fprintf(stderr, "hermes: %s names %s again\n", it.File, it.Written)
			}
		}
		if down == nil {
			return updRolledBack
		}
	default:
		rejectVersion(ctx, runner.DB, p.ID, items, res, time.Now()) // released by a person, it is not tried again by itself either
		for _, it := range items {
			record(fmt.Sprintf("the update of %s to %s failed and needs a person: %v", itemLabel(it), it.From, res.Err))
			reportOf(ctx).outcome(u.Group, it, updFailed, fmt.Sprintf("failed and not undone (plan %s): %v", p.ID, res.Err))
		}
		fmt.Fprintf(stderr, "hermes: the update of %s failed and was not undone (%v): look at %s (plan %s), then `hermes update resolve %s`\n",
			labels(items), res.Err, items[0].Service, p.ID, items[0].Service)
	}
	return updFailed
}

// endChanged ends an interrupted plan whose steps this Hermes, or its manifest, plans otherwise: no run can carry it on, so it is recorded as failed
// and holds its service until a person releases it (hermes update resolve). It returns why.
func endChanged(ctx context.Context, db *state.DB, pending string, p pendingUpdate, rec state.Plan, record func(string), err error) error {
	way := "carried on"
	if executor.DecodeUndoing(rec.Error) != nil {
		way = "undone further"
	}
	err = fmt.Errorf("it cannot be %s from step %d of %d and needs a person: %w", way, rec.Done+1, len(rec.Steps), err)
	if uerr := db.UpdatePlan(ctx, p.ID, rec.Done, state.PlanFailed, err.Error(), time.Now().UTC()); uerr == nil {
		_ = os.Remove(pending)
	}
	record(fmt.Sprintf("the %s of %s failed: %v", p.what(), labels(p.all()), err))
	return err
}

// takeBack takes a live pair's copy back from its update p.Of, as it was planned (p, kept in pending until its plan ends, so that a restart carries it
// on as it does an update). Once started it runs to its end, as applyOne's does. An error means that no plan ran.
func takeBack(ctx context.Context, u update.Updater, runner *executor.Runner, record func(string), pending string, p pendingUpdate) (executor.Result, error) {
	ctx = context.WithoutCancel(ctx)
	if err := p.save(pending); err != nil {
		return executor.Result{}, err
	}
	items := p.all()
	res, err := runner.Run(ctx, u.RollbackPlanFor(p.ID, p.Of, items))
	if err != nil {
		switch rec, rerr := runner.DB.GetPlan(ctx, p.ID); {
		case rerr != nil:
		case rec == nil:
			_ = os.Remove(pending) // refused before it started: nothing to carry on
		case errors.Is(err, executor.ErrChanged):
			err = endChanged(ctx, runner.DB, pending, p, *rec, record, err)
		}
		return res, err
	}
	switch res.Status {
	case state.PlanRunning: // it could not be recorded: it stays pending
		return res, nil
	case state.PlanDone:
		record(fmt.Sprintf("taken back from the update %s, which committed here, because a copy after it failed: it runs %s again on its data from before",
			p.Of, update.Short(items[0].OldID)))
	default:
		record(fmt.Sprintf("the rollback %s of the update %s failed and needs a person: %v", p.ID, p.Of, res.Err))
	}
	_ = os.Remove(pending)
	return res, nil
}

// pruneArchives removes the files from before of the service's older updates once this one committed, keeping the newest update.ArchivesKept: a
// nightly update would otherwise fill the disk with archives (Joplin's is 300 MB). An update whose plan failed and needs a person, or still
// runs, keeps its files. Failing to remove one is said and changes nothing else.
func pruneArchives(ctx context.Context, u update.Updater, runner *executor.Runner, planID string, items []update.HomeItem, stdout, stderr io.Writer) {
	protect := func(id string) bool {
		rec, err := runner.DB.GetPlan(ctx, id)
		return err != nil || (rec != nil && rec.Status != state.PlanDone && rec.Status != state.PlanUndone)
	}
	keys := []string{update.KeyOf(planID)}
	if u.Group == "" {
		for _, it := range items { // the keys of a service outside the groups before hermes #284: one per image
			keys = append(keys, "update-"+strings.ReplaceAll(itemLabel(it), "/", "-"))
		}
	}
	removed, err := update.PruneArchives(filepath.Dir(u.Archive(planID)), keys, update.ArchivesKept, protect)
	if len(removed) > 0 {
		fmt.Fprintf(stdout, "removed the files of %d older updates (the newest %d are kept): %s\n", len(removed), update.ArchivesKept, strings.Join(removed, ", "))
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: removing older update archives: %v\n", err)
	}
}

// itemLabel names an item as the plan prints it: the service, or service/compose service when they differ.
func itemLabel(it update.HomeItem) string {
	if it.Compose == "" || it.Compose == it.Service {
		return it.Service
	}
	return it.Service + "/" + it.Compose
}

// labels names the images of one plan, as itemLabel does each.
func labels(items []update.HomeItem) string {
	var out []string
	for _, it := range items {
		out = append(out, itemLabel(it))
	}
	return strings.Join(out, " and ")
}

// updatedImage is the image a service runs right after its update (its container, as Docker has it now), for the backups' follow request.
var updatedImage = func(ctx context.Context, it update.HomeItem) (*api.SyncImage, error) {
	r, err := runningOf(ctx, dockeract.New(dockeract.DefaultSocket), it.Dir, it.Compose)
	if err != nil {
		return nil, err
	}
	if r.ImageID == "" {
		return nil, fmt.Errorf("%s has no container", it.Compose)
	}
	digests := r.Digests
	if it.From != "" && !slices.Contains(digests, it.From) {
		digests = append(slices.Clone(digests), it.From) // the digest the update pulled: the backup pulls it, then checks the ID
	}
	return &api.SyncImage{Service: it.Service, Ref: followedRef(it), ID: r.ImageID, Digests: digests}, nil
}

// followedRef is the image reference a backup must hold after following it: the compose file's, or the one a move wrote there.
func followedRef(it update.HomeItem) string {
	if it.To != "" {
		return standby.Normalize(it.To)
	}
	return it.Ref
}

// moveOf is the move of the item's compose tag a backup makes in its own compose file (nil when the update moves none).
func moveOf(it update.HomeItem) *api.SyncMove {
	if it.To == "" {
		return nil
	}
	return &api.SyncMove{Service: it.Service, Compose: it.Compose, From: it.Written, To: it.To}
}

// groupPlan is the plan of a group's home with each move of a compose tag checked with the group's backups (checkMoves).
func groupPlan(ctx context.Context, m *manifest.Manifest, group, self, home string, only []string) (update.HomePlan, error) {
	plan, err := homePlanner(m, group, self, home).Plan(ctx, only)
	if err != nil {
		return plan, err
	}
	checkMoves(ctx, &plan, m.FailoverGroups[group].Backups, func(ctx context.Context, backup string, mv *api.SyncMove) error {
		return askBackupToCheck(ctx, m, self, backup, group, mv)
	})
	return plan, nil
}

// checkMoves asks every backup whether its compose file can follow each move of a compose tag the plan makes, before anything moves: a move that
// one backup cannot follow is held (NOFOLLOW, update.HomeItem.HoldMove). Moving the home's file alone would leave that backup to promote the old
// version on data the new one may have migrated.
func checkMoves(ctx context.Context, plan *update.HomePlan, backups []string, check func(ctx context.Context, backup string, mv *api.SyncMove) error) {
	for i := range plan.Items {
		it := &plan.Items[i]
		mv := moveOf(*it)
		if it.Action != update.HomeUpdate || mv == nil {
			continue
		}
		var why []string
		for _, b := range backups {
			if err := check(ctx, b, mv); err != nil {
				why = append(why, fmt.Sprintf("%s cannot follow the move: %s", b, strings.Join(strings.Fields(err.Error()), " ")))
			}
		}
		if len(why) > 0 {
			it.HoldMove(strings.Join(why, "; "))
		}
	}
}

// followUpdate asks every backup of the group to follow the update of it (img is the image it runs now; nil when it could not be read), and
// judges each answer: the backup must hold the new image afterwards. An image of it that the backup left UNKNOWN (it took the home to run no
// container of it: the home's catalog still listed the old one, hermes #259), SHIP, or did not plan at all is a failure, as a failed pull is.
// Each backup is asked even when one before it did not follow (docs/rollout/second-backup.md): a later backup left behind would promote an old image. Non-zero when
// one did not follow.
func followUpdate(ctx context.Context, backups []string, group, self string, it update.HomeItem, img *api.SyncImage,
	ask func(ctx context.Context, backup string, img *api.SyncImage) (update.Plan, bool, error), record func(string), stdout, stderr io.Writer) int {
	code := 0
	for _, backup := range backups {
		fmt.Fprintf(stdout, "asking %s to follow...\n", backup)
		sp, older, err := ask(ctx, backup, img)
		if err != nil {
			record(fmt.Sprintf("%s did not follow the update of %s: %v", backup, it.Service, err))
			fmt.Fprintf(stderr, "hermes: %s is updated here, but %s did not follow (%v): run `hermes update services --sync-standby %s` there before anything else\n", it.Service, backup, err, group)
			code = 1
			continue
		}
		if older && img != nil {
			fmt.Fprintf(stdout, "%s runs a Hermes that takes no image in the request: it follows %s's catalog\n", backup, self)
		}
		if sp.Count(update.Failed) > 0 {
			record(fmt.Sprintf("%s did not follow the update of %s: %s", backup, it.Service, sp.Summary()))
			fmt.Fprintf(stderr, "hermes: %s is updated here, but %s could not pull every image (%s):\n", it.Service, backup, sp.Summary())
			printUpdatePlan(stderr, sp, true)
			fmt.Fprintf(stderr, "run `hermes update services --sync-standby %s` there before anything else\n", group)
			code = 1
			continue
		}
		if why := sp.NotFollowed(followedRef(it)); why != "" {
			record(fmt.Sprintf("%s did not follow the update of %s: %s", backup, it.Service, why))
			fmt.Fprintf(stderr, "hermes: %s is updated here, but %s does not hold its new image (%s; %s):\n", it.Service, backup, why, sp.Summary())
			printUpdatePlan(stderr, sp, true)
			fmt.Fprintf(stderr, "run `hermes update services --sync-standby %s` there before anything else\n", group)
			code = 1
			continue
		}
		fmt.Fprintf(stdout, "%s follows: %s\n", backup, sp.Summary())
	}
	return code
}

// askBackupToSync is the signed POST /v1/update/sync to a backup of the group; it answers once its pulls are done. img, when not nil, is the image
// the home has just updated a service to; older is true when the backup's Hermes refused it (an unknown field) and was asked again without it.
func askBackupToSync(ctx context.Context, m *manifest.Manifest, self, backup, group string, img *api.SyncImage, mv *api.SyncMove) (sp update.Plan, older bool, err error) {
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		return sp, false, errors.New("this host has no host key to ask with")
	}
	sign := func(req *http.Request, body []byte) error { return hostSigner(k, self)(req, body, backup) }
	return requestSync(ctx, peerBase(m.Hosts[backup])+"/v1/update/sync", backup, sign, api.SyncRequest{Group: group, Updated: img, Move: mv})
}

// askBackupToCheck asks a backup whether its compose file can follow the move (the signed sync request with check set): nil when it can. It
// changes nothing there.
func askBackupToCheck(ctx context.Context, m *manifest.Manifest, self, backup, group string, mv *api.SyncMove) error {
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		return errors.New("this host has no host key to ask with")
	}
	sign := func(req *http.Request, body []byte) error { return hostSigner(k, self)(req, body, backup) }
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return requestCheck(ctx, peerBase(m.Hosts[backup])+"/v1/update/sync", backup, sign, group, mv)
}

// requestCheck posts the check of a move. A backup that answers 400 runs a Hermes from before moves were followed: it cannot follow one.
func requestCheck(ctx context.Context, url, backup string, sign func(*http.Request, []byte) error, group string, mv *api.SyncMove) error {
	_, status, err := postSync(ctx, url, backup, sign, api.SyncRequest{Group: group, Move: mv, Check: true})
	if status == http.StatusBadRequest {
		return fmt.Errorf("its Hermes does not follow a move of a compose tag (deploy it first): %v", err)
	}
	return err
}

// requestSync posts the sync request, and when the backup answers 400 to one that names the updated image (a Hermes from before the field, which
// refuses an unknown field) asks again with the group alone: that backup follows the home's catalog, as before.
func requestSync(ctx context.Context, url, backup string, sign func(*http.Request, []byte) error, req api.SyncRequest) (update.Plan, bool, error) {
	sp, status, err := postSync(ctx, url, backup, sign, req)
	if status == http.StatusBadRequest && req.Updated != nil {
		req.Updated, req.Move = nil, nil
		sp, _, err = postSync(ctx, url, backup, sign, req)
		return sp, true, err
	}
	return sp, false, err
}

func postSync(ctx context.Context, url, backup string, sign func(*http.Request, []byte) error, sr api.SyncRequest) (update.Plan, int, error) {
	var sp update.Plan
	body, _ := json.Marshal(sr)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return sp, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := sign(req, body); err != nil {
		return sp, 0, err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Minute}).Do(req)
	if err != nil {
		return sp, 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return sp, resp.StatusCode, fmt.Errorf("%s answered %s: %s", backup, resp.Status, strings.TrimSpace(string(b)))
	}
	return sp, resp.StatusCode, json.Unmarshal(b, &sp)
}

// servedElsewhere is the host that serves the group while it is promoted ("" when it is self, or none is recorded).
func servedElsewhere(ctx context.Context, group, self string, db *state.DB) (string, error) {
	places, err := db.Placements(ctx)
	if err != nil {
		return "", err
	}
	if owner := places[group].Owner; owner != self {
		return owner, nil
	}
	return "", nil
}

// homeProblems are the reasons the home must not update now: the kill switch, a group that is promoted (the backup serves: the home's copies are
// stopped), a home whose self-fence has stopped them, a plan of the group running here (a receive), or one that failed and needs a person.
func homeProblems(ctx context.Context, group, self string, db *state.DB) []string {
	var p []string
	if _, err := os.Stat(defaultKillSwitch()); err == nil {
		p = append(p, "the kill switch is set")
	}
	if owner, err := servedElsewhere(ctx, group, self, db); err != nil {
		p = append(p, err.Error())
	} else if owner != "" {
		p = append(p, "the group is promoted ("+owner+" serves it): fail it back first")
	}
	// what the self-fence stopped is its own to start: an update would start it on a home that cannot tell whether the group moved
	if rec, err := readSelfFence(selfFencePath(group)); err != nil {
		p = append(p, "the self-fence's record: "+err.Error())
	} else if rec.State.Fenced && len(rec.Stopped) > 0 {
		p = append(p, "the self-fence has stopped "+copyList(rec.Stopped)+": this home was cut off")
	}
	if run, err := db.RunningPlan(ctx, group); err != nil {
		p = append(p, err.Error())
	} else if run != nil {
		p = append(p, "plan "+run.ID+" ("+run.Kind+") is running here")
	}
	if f := failedPlan(ctx, db, group); f != nil {
		p = append(p, needsPerson(f))
	}
	return p
}

// healthTCP is a service's health.tcp with {host} made self's tailnet address, the address the service binds its port to.
func healthTCP(m *manifest.Manifest, self string) func(string) string {
	return func(s string) string {
		return strings.ReplaceAll(m.Services[s].Health.TCP, "{host}", m.Hosts[self].Tailnet)
	}
}

// homePlanner is the home's plan over the real compose, Docker and registry.
func homePlanner(m *manifest.Manifest, group, self, home string) *update.HomePlanner {
	c := &standby.Checker{M: m, Group: group, Self: self, Home: home, Compose: standby.ComposeCLI}
	d := dockeract.New(dockeract.DefaultSocket)
	h := &update.HomePlanner{Group: group, Self: self, Uses: c.Uses,
		Running: func(ctx context.Context, dir, compose string) (update.Running, error) {
			return runningOf(ctx, d, dir, compose)
		},
		Remote: remoteDigest,
		Locked: func(s string) string {
			if l := m.Services[s].VersionLock; l != nil {
				return l.Image
			}
			return ""
		},
		HealthHTTP: func(s string) string { return m.Services[s].Health.HTTP },
		HealthTCP:  healthTCP(m, self),
		Paths:      func(s string) []string { return failback.ServiceArchivePaths(m, group, s) },
		Archive:    func(s string) []string { return m.Services[s].Update.Archive },
		NoArchive:  func(s string) []string { return m.Services[s].Update.NoArchive },
		Compose:    standby.ComposeCLI, HomeDir: home,
	}
	withVersions(h, m)
	// the home moves its own compose file; each backup moves its own as the follow asks (checkMoves first). A copy outside the group has nobody
	// to move it.
	h.MoveTags, h.ImageAt = true, update.ImageAt
	backups := m.FailoverGroups[group].Backups
	h.Copies = func(s string) []string {
		var out []string
		for _, f := range m.Services[s].Fallbacks {
			if !slices.Contains(backups, f) {
				out = append(out, f)
			}
		}
		return out
	}
	return h
}

// withVersions has the planner read versions from the registry's tag lists (hermes #277), with one client for the plan so that each repository is
// asked once, and the manifest's update range of each service.
func withVersions(h *update.HomePlanner, m *manifest.Manifest) {
	c := registry.New()
	h.Tags = c.Tags
	h.TagDigest = c.Digest
	h.Remote = remoteOr(h.Remote, c.Digest)
	h.Range = func(s, compose string) string { return m.Services[s].Update.For(compose) }
	h.Changelog = func(s string) string { return m.Services[s].Changelog }
	h.Forge = forgeClient
	h.Upstream = func(s, compose string) string { return m.Services[s].Upstream.For(compose) }
	h.Accepted = func(s, id string) string { return m.Services[s].AcceptedAdvisories[id] }
}

// forgeClient is one client for the process: the update task plans again when it applies, and GitHub counts every request (forge.Client).
var forgeClient = forge.New()

// updateWindow is the maintenance window an update run keeps open on this host (hermes #276): before each service it is opened, or extended, for
// that service's budget (update.Updater.Budget), so that a long run never outlives it and a run that dies leaves one that ends within a service's
// budget. A window someone else opened is left as it is. close ends the run's own window.
type updateWindow struct {
	path, reason string
	owned        bool
	now          func() time.Time
}

// updateWindowReason is the reason of the window a run opens to update the services of what: this host, or a group.
func updateWindowReason(what string) string { return "updating " + what + "'s services" }

// isUpdateWindow says whether a window with this reason was opened by an update run (updateWindowReason) or a pair's update (pairAgent.prepare), not a person.
func isUpdateWindow(reason string) bool {
	return strings.HasPrefix(reason, "updating ") && (strings.HasSuffix(reason, "'s services") || strings.HasSuffix(reason, " together"))
}

func (w *updateWindow) cover(d time.Duration) {
	now := time.Now()
	if w.now != nil {
		now = w.now()
	}
	st, _ := maintenance.Read(w.path, now)
	switch {
	case st.Active && (!w.owned || st.Reason != w.reason):
		return // the owner's own window (or one opened since): theirs to end
	case st.Active && st.Remaining(now) >= d:
		return
	}
	d = min(max(d, maintenance.Min), maintenance.Max)
	if _, err := maintenance.Open(w.path, now, d, w.reason); err == nil {
		w.owned = true
	}
}

func (w *updateWindow) close() {
	if !w.owned {
		return
	}
	if st, _ := maintenance.Read(w.path, time.Now()); st.Reason == w.reason {
		_ = maintenance.Close(w.path)
	}
}

// homeUpdater makes the plans over the real Docker, compose, helper container and Caddy maintenance folder.
func homeUpdater(m *manifest.Manifest, group, self, home string) update.Updater {
	h := m.Hosts[self]
	u := update.Updater{Group: group, HomeDir: home, Public: h.Public,
		Steps: &executor.Steps{Home: home, Compose: executor.DockerCompose{}, Health: executor.DockerHealth, Root: executor.DockerRoot{}, HTTP: executor.HTTPAt,
			TCP: executor.DialTCP},
		Pull: func(ctx context.Context, from string) error {
			return dockerCLI(ctx, 15*time.Minute, "pull", "-q", from)
		},
		Tag: func(ctx context.Context, image, ref string) error {
			return dockerCLI(ctx, 30*time.Second, "tag", image, ref)
		},
		Running: func(ctx context.Context, dir, compose string) (update.Running, error) {
			return runningOf(ctx, dockeract.New(dockeract.DefaultSocket), dir, compose)
		},
	}
	if h.MaintenancePages != "" {
		u.Pages = absUnder(home, h.MaintenancePages)
	}
	return u
}

// runningOf is the container of a compose service and its image: `docker compose ps -a -q`, then the container and the image.
func runningOf(ctx context.Context, d *dockeract.Client, dir, compose string) (update.Running, error) {
	var r update.Running
	cmd := exec.CommandContext(ctx, "docker", "compose", "ps", "-a", "-q", compose)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return r, fmt.Errorf("docker compose ps in %s: %w", dir, err)
	}
	id := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if id == "" {
		return r, nil // not created
	}
	out, err = exec.CommandContext(ctx, "docker", "inspect", "-f",
		`{{.Name}}|{{.Image}}|{{.State.Status}}|{{if .State.Health}}yes{{end}}|{{index .Config.Labels "com.docker.compose.project.config_files"}}`, id).Output()
	if err != nil {
		return r, fmt.Errorf("docker inspect %s: %w", id, err)
	}
	f := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(f) != 5 {
		return r, fmt.Errorf("docker inspect %s: %q", id, out)
	}
	r.Container, r.ImageID, r.State, r.Healthy = strings.TrimPrefix(f[0], "/"), f[1], f[2], f[3] == "yes"
	for _, cf := range strings.Split(f[4], ",") {
		if cf = strings.TrimSpace(cf); cf != "" {
			r.ComposeFiles = append(r.ComposeFiles, cf)
		}
	}
	ims, err := d.Images(ctx)
	if err != nil {
		return r, err
	}
	for _, im := range ims {
		if im.ID == r.ImageID {
			r.Digests = im.Digests
		}
	}
	if v, err := exec.CommandContext(ctx, "docker", "image", "inspect", "-f",
		`{{index .Config.Labels "org.opencontainers.image.version"}}|{{index .Config.Labels "org.opencontainers.image.source"}}`, r.ImageID).Output(); err == nil {
		r.Version, r.Source, _ = strings.Cut(strings.TrimSpace(string(v)), "|")
	}
	return r, nil
}

// remoteDigest asks the registry what a tag points at now, without pulling (`docker buildx imagetools inspect`): repository@sha256:...
func remoteDigest(ctx context.Context, ref string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "buildx", "imagetools", "inspect", ref, "--format", "{{json .Manifest}}")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if strings.Contains(msg, "unknown flag") || strings.Contains(msg, "unknown command") || strings.Contains(msg, "is not a docker command") {
			// an old Docker (Iolaus's): its error must not read as "no registry has it", which says the image was built here
			return "", fmt.Errorf("%w: %s", update.ErrCannotAsk, firstLine(msg))
		}
		return "", fmt.Errorf("%v: %s", err, msg)
	}
	var man struct {
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal(out.Bytes(), &man); err != nil || !strings.HasPrefix(man.Digest, "sha256:") {
		return "", fmt.Errorf("imagetools inspect %s: no digest in %q", ref, strings.TrimSpace(out.String()))
	}
	return imageref.Repo(ref) + "@" + man.Digest, nil
}

// remoteOr is ask, or, on a host whose Docker cannot ask (update.ErrCannotAsk: Iolaus's has no `imagetools inspect --format`), the registry's
// HTTP API through digest: what the tag points at, the same index digest Docker pulls by. A registry that has no such image says so
// (registry.ErrNotFound, which reads a bare name as built here); any other failure keeps the service UNKNOWN, never BUILT.
func remoteOr(ask func(context.Context, string) (string, error), digest func(ctx context.Context, ref, tag string) (string, error)) func(context.Context, string) (string, error) {
	return func(ctx context.Context, ref string) (string, error) {
		from, err := ask(ctx, ref)
		if !errors.Is(err, update.ErrCannotAsk) {
			return from, err
		}
		_, tag, _ := imageref.Split(ref)
		if tag == "" {
			tag = "latest"
		}
		d, rerr := digest(ctx, ref, tag)
		switch {
		case errors.Is(rerr, registry.ErrNotFound):
			return "", rerr
		case rerr != nil:
			return "", fmt.Errorf("%w; the registry's API: %v", err, rerr)
		}
		return imageref.Repo(ref) + "@" + d, nil
	}
}

func printHomePlan(w io.Writer, p update.HomePlan) {
	if p.Group == "" {
		fmt.Fprintf(w, "%s: its services outside the failover groups against the registry\n", p.Home)
	} else {
		fmt.Fprintf(w, "group %s: the home %s against the registry\n", p.Group, p.Home)
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICE\tIMAGE\tVERSION\tUPDATE\tACTION\tDETAIL")
	for _, it := range p.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", itemLabel(it), shortRef(it.Ref), versionShown(it), orDash(it.Range), strings.ToUpper(it.Action), it.Detail)
	}
	tw.Flush()
	for _, u := range p.Unread {
		fmt.Fprintf(w, "not read: %s\n", u)
	}
	var newer, notes []string
	for _, it := range p.Items {
		for _, n := range it.Newer {
			newer = append(newer, fmt.Sprintf("  %s\t%s\t%s\t%s\t%s", itemLabel(it), n.Version, n.Level, newerWhy(n), n.Notes))
		}
		if it.Unchecked != "" {
			notes = append(notes, fmt.Sprintf("  %s: not checked for security fixes: %s", itemLabel(it), it.Unchecked))
		}
		if it.Note != "" {
			notes = append(notes, fmt.Sprintf("  %s: %s", itemLabel(it), it.Note))
		}
	}
	if lines := securityLines(p.Items); len(lines) > 0 {
		fmt.Fprintf(w, "\nsecurity advisories for the versions that run:\n")
		for _, l := range lines {
			fmt.Fprintf(w, "  %s\n", l.text)
		}
	}
	if lines := acceptedLines(p.Items); len(lines) > 0 {
		fmt.Fprintf(w, "\naccepted security advisories, no fix yet:\n")
		for _, l := range lines {
			fmt.Fprintf(w, "  %s\n", l)
		}
	}
	if len(newer) > 0 {
		fmt.Fprintf(w, "\nnewer versions not taken:\n")
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, l := range newer {
			fmt.Fprintln(tw, l)
		}
		tw.Flush()
	}
	var takes []string
	for _, it := range p.Items {
		if it.Action == update.HomeUpdate && it.Candidate != "" && it.ReleaseNotes != "" {
			takes = append(takes, fmt.Sprintf("  %s\t%s\t%s", itemLabel(it), it.Candidate, it.ReleaseNotes))
		}
	}
	if len(takes) > 0 {
		fmt.Fprintf(w, "\nrelease notes of the versions to take:\n")
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, l := range takes {
			fmt.Fprintln(tw, l)
		}
		tw.Flush()
	}
	if len(notes) > 0 {
		fmt.Fprintf(w, "\nversions not read:\n%s\n", strings.Join(notes, "\n"))
	}
	if lines := archiveLines(p.Items); len(lines) > 0 {
		fmt.Fprintf(w, "\narchived before the update (the service is down meanwhile), and all a rollback restores:\n")
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, l := range lines {
			fmt.Fprintln(tw, l)
		}
		tw.Flush()
	}
	if lines := notKept(p.Items); len(lines) > 0 {
		fmt.Fprintf(w, "\nread-write data an update keeps no copy of, so a rollback could not put it back (name it under data, or under update.no_archive when that is meant):\n")
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, l := range lines {
			fmt.Fprintf(tw, "  %s\t%s\n", l.service, l.paths)
		}
		tw.Flush()
	}
	parts := []string{fmt.Sprintf("%d to update", p.Count(update.HomeUpdate)), fmt.Sprintf("%d current", p.Count(update.HomeCurrent))}
	for _, c := range []struct{ action, what string }{{update.HomeLocked, "held"}, {update.HomeBuilt, "built here"}, {update.HomeStopped, "stopped"},
		{update.HomeNoHealth, "without a health check"}, {update.HomeNoBackup, "without a backup"}, {update.HomeBusy, "busy runners"},
		{update.HomePaired, "paired"}, {update.HomeOutside, "outside their range"}, {update.HomeManual, "updated by hand"},
		{update.HomeNoFollow, "held by a backup"}, {update.HomeRejected, "rejected here"},
		{update.HomePair, "updated with their pair from another host"}, {update.HomeUnknown, "unknown"}} {
		if n := p.Count(c.action); n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, c.what))
		}
	}
	fmt.Fprintf(w, "\n%d services: %s.\n", len(p.Items), strings.Join(parts, ", "))
}

// securityLine is one advisory that covers a version that runs; key names it, by service, so that a project's several images say it once.
// item is the image it was found on.
type securityLine struct{ key, item, text string }

// securityLines are the items' advisories. One the plan's update fixes is left out: it says so again if the update does not go through. So is a
// copy's of a pair that another host updates and reports, and one the manifest accepts while it has no fix (acceptedLines). An accepted one that
// has a fix now has a key of its own, so that it is said even when it was said before it was accepted.
func securityLines(items []update.HomeItem) []securityLine {
	var out []securityLine
	seen := map[string]bool{}
	for _, it := range items {
		for _, a := range it.Advisories {
			key := it.Service + ":" + a.ID
			if a.Taken || a.Settled() || it.Action == update.HomePair || seen[key] {
				continue
			}
			seen[key] = true
			text := fmt.Sprintf("%s: %s runs and is covered by %s (%s): %s", itemLabel(it), orDash(it.Current), a.ID, orDash(a.Severity), a.Summary)
			if a.Unclear {
				text = fmt.Sprintf("%s: %s runs, look whether %s (%s) covers it, its versions could not be read: %s", itemLabel(it), orDash(it.Current), a.ID, orDash(a.Severity), a.Summary)
			}
			if a.Fixed != "" {
				text += "; fixed in " + a.Fixed
			}
			if a.Accepted != "" {
				key += ":fixed"
				text += " (accepted in the manifest while it had no fix)"
			}
			out = append(out, securityLine{key, itemLabel(it), text + " " + a.URL})
		}
	}
	return out
}

// acceptedLines are the advisories the manifest accepts and that have no fix yet, each once per service, with the reason.
func acceptedLines(items []update.HomeItem) []string {
	var out []string
	seen := map[string]bool{}
	for _, it := range items {
		for _, a := range it.Advisories {
			key := it.Service + ":" + a.ID
			if a.Taken || !a.Settled() || it.Action == update.HomePair || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, fmt.Sprintf("%s: %s (%s): %s %s", itemLabel(it), a.ID, orDash(a.Severity), a.Accepted, a.URL))
		}
	}
	return out
}

// newerWhy is why a newer version is not taken, and whether its notes speak of security fixes.
func newerWhy(n update.Newer) string {
	if n.Security == "" {
		return n.Why
	}
	return n.Why + " [security fixes in the notes of " + n.Security + "]"
}

// archiveLines are what each update of the plan archives (hermes #349), one line per plan (update.Batches: the images of one project share one
// archive), so that the downtime can be judged before --apply: "nothing" when it archives no data, and "(update.archive)" when the manifest
// limits it.
func archiveLines(items []update.HomeItem) []string {
	var out []string
	for _, b := range update.Batches(items) {
		var paths []string
		scoped := false
		for _, it := range b {
			for _, d := range it.Paths {
				if !slices.Contains(paths, d) {
					paths = append(paths, d)
				}
			}
			scoped = scoped || it.Scoped
		}
		what := "nothing"
		if len(paths) > 0 {
			what = strings.Join(paths, ", ")
		}
		if scoped {
			what += "\t(update.archive)"
		}
		out = append(out, "  "+b[0].Service+"\t"+what)
	}
	return out
}

// serviceData is a service and the data of it an update keeps no copy of.
type serviceData struct{ service, paths string }

// notKept is what the updates of the items keep no copy of (update.HomeItem.NotKept), one line per service.
func notKept(items []update.HomeItem) []serviceData {
	var order []string
	by := map[string][]string{}
	for _, it := range items {
		for _, p := range it.NotKept {
			if len(by[it.Service]) == 0 {
				order = append(order, it.Service)
			}
			if !slices.Contains(by[it.Service], p) {
				by[it.Service] = append(by[it.Service], p)
			}
		}
	}
	var out []serviceData
	for _, s := range order {
		out = append(out, serviceData{s, strings.Join(by[s], ", ")})
	}
	return out
}

// versionShown is an item's version as the plan prints it: the version that runs (from the tag list, else "-"), and the version it would take or
// its moving tag points at: "12.1.0 -> 12.1.2".
func versionShown(it update.HomeItem) string {
	v := orDash(it.Current)
	if it.Candidate != "" && it.Candidate != it.Current {
		v += " -> " + it.Candidate
	}
	return v
}

// shortRef is an image reference without its digest pin, which the plan's JSON keeps.
func shortRef(ref string) string {
	repo, tag, _ := imageref.Split(ref)
	if tag == "" {
		return repo
	}
	return repo + ":" + tag
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
