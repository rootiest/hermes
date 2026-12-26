// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"io"
	"sync"

	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// The ends of one service's update, as an update run reports them (updateReport).
const (
	updApplied    = "applied"     // healthy on the new version (the commit), and the backups followed
	updRolledBack = "rolled-back" // the new version did not get healthy: the old one runs again on its data from before
	updFailed     = "failed"      // it failed and was not undone, or is not back as it was after its rollback, or a backup did not follow: it needs a person
	updRefused    = "refused"     // not started: the kill switch, a plan running, a group not idle
)

// updateOutcome is how one service's update ended.
type updateOutcome struct {
	Group  string          `json:"group,omitempty"` // its failover group ("" outside the groups)
	Item   update.HomeItem `json:"item"`
	Result string          `json:"result"`
	Detail string          `json:"detail,omitempty"`
}

// updateReport collects what an update run planned and how each service ended, for a caller that needs more than the printed text and the exit
// code (the scheduled update task, hermes #278). Every method is safe on a nil report: the command line passes none.
type updateReport struct {
	mu       sync.Mutex
	Plans    []update.HomePlan `json:"plans"`
	Outcomes []updateOutcome   `json:"outcomes,omitempty"`
	Notes    []string          `json:"notes,omitempty"`
	// Interrupted are the updates a dry run found cut off: an applying run carries them on before it plans.
	Interrupted []interruptedUpdate `json:"interrupted,omitempty"`
	// Unfollowed are the updates, by group, a dry run found a backup has not followed: an applying run asks it again before it plans.
	Unfollowed map[string][]unfollowed `json:"unfollowed,omitempty"`
}

func (r *updateReport) unfollowed(group string, u unfollowed) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Unfollowed == nil {
		r.Unfollowed = map[string][]unfollowed{}
	}
	r.Unfollowed[group] = append(r.Unfollowed[group], u)
}

func (r *updateReport) interrupted(u interruptedUpdate) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Interrupted = append(r.Interrupted, u)
}

func (r *updateReport) plan(p update.HomePlan) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Plans = append(r.Plans, p)
}

func (r *updateReport) outcome(group string, it update.HomeItem, result, detail string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Outcomes = append(r.Outcomes, updateOutcome{Group: group, Item: it, Result: result, Detail: detail})
}

// note keeps a reason the run did less than it planned that belongs to no single service (a group not idle, the kill switch).
func (r *updateReport) note(s string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Notes = append(r.Notes, s)
}

// notFollowed turns the service's last outcome from applied to failed: the home is updated, but a backup did not follow.
func (r *updateReport) notFollowed(service, detail string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.Outcomes) - 1; i >= 0; i-- {
		if r.Outcomes[i].Item.Service == service {
			r.Outcomes[i].Result, r.Outcomes[i].Detail = updFailed, detail
			return
		}
	}
}

type reportKey struct{}

// withReport is ctx carrying the report the update run fills (reportOf).
func withReport(ctx context.Context, r *updateReport) context.Context {
	return context.WithValue(ctx, reportKey{}, r)
}

// reportOf is the report ctx carries, nil when none (the command line).
func reportOf(ctx context.Context) *updateReport {
	r, _ := ctx.Value(reportKey{}).(*updateReport)
	return r
}

type stopKey struct{}

// withStop gives an update run the question it asks before each service: stop, when it says true, and the services left are taken by the next run.
// The update task asks it when Hermes is stopping (tasks.Finisher, hermes #366): the run itself is never canceled, since a service stopped between
// its steps could not be undone.
func withStop(ctx context.Context, stop func() bool) context.Context {
	return context.WithValue(ctx, stopKey{}, stop)
}

// stopBefore reports whether the run must stop before it updates what, and when it must, says so on stderr and in the report: what is not reached
// is skipped with that reason. The command line carries no question: it never stops here.
func stopBefore(ctx context.Context, what string, stderr io.Writer) bool {
	stop, _ := ctx.Value(stopKey{}).(func() bool)
	if stop == nil || !stop() {
		return false
	}
	why := "hermes was stopped before " + what + "; the next run takes it"
	fmt.Fprintf(stderr, "hermes: %s\n", why)
	reportOf(ctx).note(why)
	return true
}
