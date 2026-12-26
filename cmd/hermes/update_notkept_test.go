// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// What an update keeps no copy of is said in the plan, the task's note and its digest, once per service, while the service's update still goes on.
func TestDataWithoutACopyIsSaidAndHoldsNothing(t *testing.T) {
	mail := update.HomeItem{Service: "mail", Compose: "mail", Ref: "example/mail:1", Action: update.HomeUpdate, NotKept: []string{"docker/mail/config", "docker/mail/data"}}
	worker := update.HomeItem{Service: "mail", Compose: "worker", Ref: "example/mail:1", Action: update.HomeCurrent, NotKept: []string{"docker/mail/data"}}
	plan := update.HomePlan{Home: "atlas", Items: []update.HomeItem{mail, worker, {Service: "memos", Compose: "memos", Action: update.HomeCurrent}}}
	var out bytes.Buffer
	printHomePlan(&out, plan)
	_, after, ok := strings.Cut(out.String(), "keeps no copy of")
	if !ok || strings.Count(after, "docker/mail/data") != 1 || !strings.Contains(after, "update.no_archive") || strings.Contains(strings.Split(after, "\n\n")[0], "memos") {
		t.Errorf("%s", out.String())
	}
	g := newTaskRig(t)
	g.plans = []update.HomePlan{plan}
	p, err := g.t.Plan(context.Background())
	if err != nil || len(p.Items) != 1 || !strings.Contains(p.Note, "1 services with data an update keeps no copy of") {
		t.Errorf("%+v %v", p, err)
	}
	lines, seen := g.t.digestLines(state.Run{Applied: true, Status: state.StatusOK})
	n := 0
	for _, l := range lines {
		if l.section == secNotKept {
			n++
			if !seen[l.key] || !strings.Contains(l.text, "mail: an update keeps no copy of docker/mail/config, docker/mail/data") {
				t.Errorf("%+v", l)
			}
		}
	}
	if n != 1 {
		t.Errorf("%+v", lines)
	}
}
