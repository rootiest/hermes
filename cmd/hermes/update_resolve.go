// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const updateResolveUsage = `usage: hermes update resolve [--yes] [--manifest FILE] [--host H] [--state FILE] <service> | <group>   (on the host that updates it)`

// updateResolve is `hermes update resolve <service> | <group>`: after a person has put right a service whose update failed and could not be undone,
// it releases the service (or its group), so that it is updated again. It shows the plan that holds it and, with --yes, records it as undone. It
// touches no container and no data.
func updateResolve(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("update resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	yes := fs.Bool("yes", false, "release it (without it: only show what holds it)")
	rest, err := parseInterspersed(fs, args)
	if err != nil || len(rest) != 1 {
		fmt.Fprintln(stderr, updateResolveUsage)
		return 2
	}
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	return resolveUpdate(context.Background(), m, self, db, rest[0], *yes, stdout, stderr)
}

func resolveUpdate(ctx context.Context, m *manifest.Manifest, self string, db *state.DB, target string, yes bool, stdout, stderr io.Writer) int {
	key, group := target, target
	if _, ok := m.FailoverGroups[target]; !ok {
		if _, ok := m.Services[target]; !ok {
			fmt.Fprintf(stderr, "hermes: the manifest has no service and no group %q\n", target)
			return 1
		}
		if group = m.Membership(target).Group; group != "" {
			key = group
			fmt.Fprintf(stdout, "%s is updated with group %s\n", target, group)
		} else {
			key = update.LocalGroup(target)
		}
	}
	// no update runs meanwhile, so a plan that says running is one nobody drives
	ctx, release, ok := holdOrSay(ctx, target, stderr)
	if !ok {
		return 1
	}
	defer release()
	plans, err := db.Plans(ctx, key, 1)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if len(plans) == 0 || (plans[0].Status != state.PlanFailed && plans[0].Status != state.PlanRunning) {
		fmt.Fprintf(stderr, "hermes: no update holds %s on %s\n", target, self)
		return 1
	}
	p := plans[0]
	if !isUpdatePlan(p) {
		fmt.Fprintf(stderr, "hermes: what holds %s is not an update: plan %s, a %s that is %s (%s)\n", target, p.ID, p.Kind, p.Status, failoverHint(p))
		return 1
	}
	pending := ""
	if p.Status == state.PlanRunning {
		pending = pendingFor(ctx, db, group, p.ID)
	}
	undoing := executor.DecodeUndoing(p.Error) != nil
	if pending != "" && !undoing {
		fmt.Fprintf(stderr, "hermes: the %s of %s (plan %s) was cut off, and the next `hermes update` carries it on: there is nothing to release yet\n", planNoun(p), target, p.ID)
		return 1
	}
	fmt.Fprintf(stdout, "plan %s (%s) %s on %s UTC", p.ID, p.Kind, map[string]string{state.PlanFailed: "failed", state.PlanRunning: "was cut off"}[p.Status], p.Updated.Format("2006-01-02 15:04"))
	if p.Done < len(p.Steps) {
		fmt.Fprintf(stdout, " at step %d of %d: %s", p.Done+1, len(p.Steps), p.Steps[p.Done])
	}
	fmt.Fprintln(stdout)
	if p.Error != "" {
		fmt.Fprintf(stdout, "  %s\n", strings.Join(strings.Fields(executor.ErrorText(p.Error)), " "))
	}
	if pending != "" {
		fmt.Fprintln(stdout, "  Hermes tries to finish its undo again by itself: release it only when that keeps failing")
	}
	home, _ := os.UserHomeDir()
	u := update.Updater{Group: group, HomeDir: home}
	kept := strings.Replace(p.ID, "rollback-", "update-", 1)
	if _, err := os.Stat(u.Archive(kept)); err == nil {
		fmt.Fprintf(stdout, "  its data from before: %s\n", u.Archive(kept))
	}
	if dir := m.Hosts[self].MaintenancePages; dir != "" {
		service := strings.TrimPrefix(update.KeyOf(kept), "update-")
		if group != "" {
			service = strings.TrimPrefix(service, group+"-")
		}
		if page := filepath.Join(absUnder(home, dir), service); isFile(page) {
			fmt.Fprintf(stdout, "  its maintenance page is still up: remove %s once the service answers\n", page)
		}
	}
	if !yes {
		fmt.Fprintf(stdout, "Nothing was changed. Once it runs as it should, `hermes update resolve --yes %s` releases it.\n", target)
		return 0
	}
	why := "released by a person after it " + map[string]string{state.PlanFailed: "failed", state.PlanRunning: "was cut off"}[p.Status]
	text := why
	if p.Error != "" {
		text += ": " + executor.ErrorText(p.Error)
	}
	now := time.Now().UTC()
	if err := db.UpdatePlan(ctx, p.ID, p.Done, state.PlanUndone, text, now); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if pending != "" {
		_ = os.Remove(pending)
	}
	_ = db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: key, At: now, Kind: "update", Detail: fmt.Sprintf("the %s plan %s was %s", p.Kind, p.ID, why)})
	fmt.Fprintf(stdout, "%s is released: the next hermes update takes it again (a version that did not work here only when the registry offers another, or by `hermes update <service>`)\n", target)
	return 0
}

func isUpdatePlan(p state.Plan) bool { return p.Kind == "update" || p.Kind == "update-rollback" }

// planNoun names a plan of an update for a person.
func planNoun(p state.Plan) string {
	if p.Kind == "update" {
		return "update"
	}
	return "rollback"
}

// failoverHint is where a person looks after a plan that is not an update's.
func failoverHint(p state.Plan) string {
	if slices.Contains([]string{failback.KindPromote, failback.KindFailback, failback.KindMove}, p.Kind) {
		return "`hermes failover resolve " + p.ID + "`"
	}
	return "`hermes failover plans " + p.Group + "`"
}

func isFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// pendingFor is the pending file that carries the plan on ("" for none).
func pendingFor(ctx context.Context, db *state.DB, group, planID string) string {
	var groups []string
	if group != "" {
		groups = []string{group}
	}
	found, _ := interruptedUpdates(ctx, db, groups)
	for _, u := range found {
		if u.Plan.ID == planID {
			return u.File
		}
	}
	return ""
}

// failedPlan is the last plan of a group or service ("service:<id>") when it failed: nothing of it is updated until a person has looked.
func failedPlan(ctx context.Context, db *state.DB, key string) *state.Plan {
	if plans, err := db.Plans(ctx, key, 1); err == nil && len(plans) > 0 && plans[0].Status == state.PlanFailed {
		return &plans[0]
	}
	return nil
}

// needsPerson says that p holds its group or service, and how a person releases it.
func needsPerson(p *state.Plan) string {
	s := "plan " + p.ID + " (" + p.Kind + ") failed and needs a person"
	if isUpdatePlan(*p) {
		return s + " (`hermes update resolve " + strings.TrimPrefix(p.Group, update.LocalPrefix) + "`)"
	}
	return s + " (" + failoverHint(*p) + ")"
}

// heldProblems are the /problems lines of the updates that hold their service or group until a person has looked: a failed one, and one that was
// cut off and has no pending file to be carried on from (the rollback of a pair's copy by an older Hermes).
func heldProblems(ctx context.Context, m *manifest.Manifest, db *state.DB) []string {
	plans, err := db.StuckUpdates(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range plans {
		target := strings.TrimPrefix(p.Group, update.LocalPrefix)
		_, group := m.FailoverGroups[p.Group]
		if _, service := m.Services[target]; !group && !service {
			continue // no longer in the manifest: nothing of it is updated
		}
		what := "failed"
		if p.Status == state.PlanRunning {
			_, release, err := holdUpdates(ctx, updateLockPath(), 0)
			if err != nil {
				continue // it runs
			}
			release()
			group := p.Group
			if strings.HasPrefix(group, update.LocalPrefix) {
				group = ""
			}
			if pendingFor(ctx, db, group, p.ID) != "" {
				continue // carried on by itself
			}
			what = "was cut off"
		}
		out = append(out, fmt.Sprintf("the %s of %s %s and needs a person: `hermes update resolve %s` (plan %s)",
			planNoun(p), target, what, target, p.ID))
	}
	return out
}
