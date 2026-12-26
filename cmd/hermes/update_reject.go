// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// rejection is the last update of a service that was rolled back because its new version did not start or did not get healthy: an unattended run
// does not try the same images again.
type rejection struct {
	From []string  `json:"from"` // the registry digests the update took
	Plan string    `json:"plan"`
	Why  string    `json:"why"`
	At   time.Time `json:"at"`
}

// rejectedKey is where a service's rejection is kept in the state database (the policy-state table, as announcedKey).
func rejectedKey(service string) string { return "update:rejected:" + service }

// rejectVersion remembers the images of a rolled back update when it is the new version that failed it. A record that cannot be written only means
// that the next run tries them again.
func rejectVersion(ctx context.Context, db *state.DB, planID string, items []update.HomeItem, res executor.Result, now time.Time) {
	if !update.NewVersionFailed(res.Step) {
		return
	}
	saveRejection(ctx, db, items[0].Service, rejection{From: digestsOf(items), Plan: planID, Why: fmt.Sprint(res.Err), At: now.UTC()})
}

func saveRejection(ctx context.Context, db *state.DB, service string, r rejection) {
	b, _ := json.Marshal(r)
	_ = db.SaveShadow(context.WithoutCancel(ctx), rejectedKey(service), b, r.At)
}

// rejectionOf is the service's rejection (nil when it has none).
func rejectionOf(ctx context.Context, db *state.DB, service string) *rejection {
	if db == nil {
		return nil
	}
	b, _, err := db.LoadShadow(ctx, rejectedKey(service))
	var r rejection
	if err != nil || b == nil || json.Unmarshal(b, &r) != nil {
		return nil
	}
	return &r
}

func digestsOf(items []update.HomeItem) []string {
	var out []string
	for _, it := range items {
		if !slices.Contains(out, it.From) {
			out = append(out, it.From)
		}
	}
	return out
}

// holds says whether the rejection covers an update to these images, and how the plan says so. The images of one project are released together, so
// one that is new makes the update another one.
func (r *rejection) holds(items []update.HomeItem) (string, bool) {
	if r == nil || len(items) == 0 {
		return "", false
	}
	for _, d := range digestsOf(items) {
		if !slices.Contains(r.From, d) {
			return "", false
		}
	}
	return fmt.Sprintf("it did not work here on %s (%s): held until the registry offers another image; `hermes update %s` tries it again",
		r.At.Format("2006-01-02"), strings.Join(strings.Fields(r.Why), " "), items[0].Service), true
}

// holdRejected holds each service of the plan whose update would take the images that were rolled back last (REJECTED).
func holdRejected(ctx context.Context, db *state.DB, plan *update.HomePlan) {
	for _, items := range update.Batches(plan.Items) {
		why, held := rejectionOf(ctx, db, items[0].Service).holds(items)
		if key := (update.Updater{Group: plan.Group}).PlanGroup(items[0].Service); !held || failedPlan(ctx, db, key) != nil {
			continue // one that waits for a person is refused with that reason
		}
		for i := range plan.Items {
			if it := &plan.Items[i]; it.Service == items[0].Service && it.Dir == items[0].Dir && it.Action == update.HomeUpdate {
				it.Action, it.Detail = update.HomeRejected, why
			}
		}
	}
}

// pairUpdates are the updates of every copy of a pair.
func pairUpdates(p update.PairPlan) []update.HomeItem {
	var out []update.HomeItem
	for _, c := range p.Copies {
		out = append(out, p.Updates(c.Host)...)
	}
	return out
}

// codeGoOn is the code of an update run in which a service was rolled back or held: the run went on with the others, and the command exits 1.
const codeGoOn = 3

func exitOf(code int) int {
	if code == codeGoOn {
		return 1
	}
	return code
}
