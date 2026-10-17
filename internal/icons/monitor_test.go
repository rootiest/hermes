// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"strings"
	"testing"
	"time"
)

func newMonitor(t *testing.T) (*Monitor, *fakeUpstream, *evalEnv, *time.Time) {
	t.Helper()
	e, env := newEval(t, `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: worker, edge: true}
  w: {tailnet: 100.64.0.9, role: witness}
services:
  vault:
    compose: docker/vault
    home: a
    logo: rootiest-vault
    icon_targets:
      - {source: color/rootiest-vault.svg, verify: {file: vault/logo.svg}}
  gists:
    compose: docker/gists
    home: a
    logo: rootiest-gists
`)
	f, fetch := newFake(t)
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	tr := &Tracker{State: env.db, Fetcher: fetch, Sources: func() []string { return SourcesFor(e.M, "a") }, Now: func() time.Time { return now }}
	return &Monitor{Tracker: tr, Eval: e, Now: func() time.Time { return now }}, f, env, &now
}

func TestMonitorFetchesHourlyAndJudgesEveryRound(t *testing.T) {
	m, up, env, now := newMonitor(t)
	if o := m.Overview(); len(o.Targets) != 0 || o.Report == nil || o.Host != "a" || !o.EvaluatedAt.IsZero() {
		t.Fatalf("before the first round the report is empty, not nil: %+v", o)
	}
	if m.Findings() != nil {
		t.Error("no findings before the first round")
	}
	up.files["color/rootiest-vault.svg"] = "v1"
	up.commits["color/rootiest-vault.svg"] = []apiCommit{commit("c1", "feat: vault", time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC))}
	env.put(t, "vault/logo.svg", "v1")

	m.Update(bg)
	o := m.Overview()
	if len(o.Targets) != 1 || o.Targets[0].State != StateCurrent || !o.RefreshedAt.Equal(*now) || !o.EvaluatedAt.Equal(*now) {
		t.Fatalf("first round: %+v", o)
	}
	if got := codes2(o.Report, "gists"); got != "info:"+CodeUntracked {
		t.Errorf("findings: %s", got)
	}
	if n := len(up.pagesPaths); n != 1 {
		t.Fatalf("fetched once: %d", n)
	}

	// Ten minutes later the file is deployed over with other bytes: judged again, but upstream is not asked again.
	*now = now.Add(10 * time.Minute)
	env.put(t, "vault/logo.svg", "hand-edited")
	m.Update(bg)
	if n := len(up.pagesPaths); n != 1 {
		t.Errorf("not fetched again inside the hour: %d", n)
	}
	if st := m.Overview().Targets[0]; st.State != StateStale {
		t.Errorf("judged again: %+v", st)
	}
	if got := codes2(&Report{Findings: m.Findings()}, "vault"); got != "warn:"+CodeStale {
		t.Errorf("findings: %s", got)
	}
	// An hour on, upstream is asked again, and upstream changed.
	*now = now.Add(time.Hour)
	up.files["color/rootiest-vault.svg"] = "v2"
	env.put(t, "vault/logo.svg", "v2")
	m.Update(bg)
	if n := len(up.pagesPaths); n != 2 {
		t.Errorf("fetched again after the hour: %d", n)
	}
	if st := m.Overview().Targets[0]; st.State != StateCurrent || st.Upstream != Sum([]byte("v2")) {
		t.Errorf("after the redeploy: %+v", st)
	}
}

func TestMonitorKeepsTheLastReportWhenJudgingFails(t *testing.T) {
	m, up, env, _ := newMonitor(t)
	up.files["color/rootiest-vault.svg"] = "v1"
	env.put(t, "vault/logo.svg", "v1")
	m.Update(bg)
	good := m.Overview()
	if len(good.Targets) != 1 {
		t.Fatalf("setup: %+v", good)
	}
	env.db.Close() // the state database goes away
	m.Update(bg)
	o := m.Overview()
	if len(o.Targets) != 1 || o.Error == "" {
		t.Errorf("the last report is kept and the error is shown: %+v", o)
	}
}

func TestMonitorOverviewShowsFetchErrors(t *testing.T) {
	m, up, env, _ := newMonitor(t)
	env.put(t, "vault/logo.svg", "v1")
	up.pagesDown = true
	m.Update(bg)
	o := m.Overview()
	if !strings.Contains(o.FetchErrors["color/rootiest-vault.svg"], "502") {
		t.Errorf("fetch errors: %v", o.FetchErrors)
	}
	if o.Targets[0].State != StatePending {
		t.Errorf("an outage leaves the target pending, not stale: %+v", o.Targets[0])
	}
}

func TestMonitorRunStopsWithItsContext(t *testing.T) {
	m, up, env, _ := newMonitor(t)
	up.files["color/rootiest-vault.svg"] = "v1"
	env.put(t, "vault/logo.svg", "v1")
	m.EvalEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { m.Run(ctx, 5*time.Millisecond); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for len(m.Overview().Targets) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no report within 2 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}
