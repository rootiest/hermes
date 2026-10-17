// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"sync"
	"time"
)

// Monitor keeps a host's icon report fresh: it fetches upstream hourly and judges the deployed targets every few minutes (reading a local file or
// asking the service for its own icon is cheap, and a deploy of a new icon should clear its finding soon). Reads are served from memory.
type Monitor struct {
	Tracker      *Tracker
	Eval         *Evaluator
	RefreshEvery time.Duration // default 1 h
	EvalEvery    time.Duration // default 10 min
	Now          func() time.Time
	Logf         func(format string, args ...any)

	mu          sync.RWMutex
	report      *Report
	evalErr     error
	evaluatedAt time.Time
	refreshedAt time.Time
}

func (m *Monitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Update runs one round: fetch upstream when it is time, then judge.
func (m *Monitor) Update(ctx context.Context) {
	every := m.RefreshEvery
	if every <= 0 {
		every = time.Hour
	}
	if m.refreshedAt.IsZero() || m.now().Sub(m.refreshedAt) >= every {
		m.Tracker.Refresh(ctx)
		m.refreshedAt = m.now()
	}
	rep, err := m.Eval.Evaluate(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evalErr, m.evaluatedAt = err, m.now()
	if err != nil {
		if m.Logf != nil {
			m.Logf("hermes: icons: judging the targets: %v (keeping the last report)", err)
		}
		return // a report that could not be made keeps the previous one
	}
	m.report = rep
}

// Run updates after delay and then every EvalEvery, until ctx ends.
func (m *Monitor) Run(ctx context.Context, delay time.Duration) {
	every := m.EvalEvery
	if every <= 0 {
		every = 10 * time.Minute
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			m.Update(ctx)
			timer.Reset(every)
		}
	}
}

// Overview is what the API says about icons.
type Overview struct {
	*Report
	FetchErrors map[string]string `json:"fetch_errors"` // sources whose last fetch failed (the cache is kept)
	RefreshedAt time.Time         `json:"refreshed_at"` // when upstream was last fetched (zero before the first)
	EvaluatedAt time.Time         `json:"evaluated_at"`
	Error       string            `json:"error,omitempty"` // the last judging failed
}

// Overview returns the latest report, or an empty one before the first round.
func (m *Monitor) Overview() Overview {
	errs, ran := m.Tracker.Errors()
	m.mu.RLock()
	defer m.mu.RUnlock()
	o := Overview{Report: m.report, FetchErrors: map[string]string{}, RefreshedAt: ran, EvaluatedAt: m.evaluatedAt}
	if o.Report == nil {
		o.Report = &Report{Host: m.Eval.Self, Targets: []TargetStatus{}, Untracked: []string{}, Findings: []Finding{}}
	}
	for k, v := range errs {
		o.FetchErrors[k] = v.Error()
	}
	if m.evalErr != nil {
		o.Error = m.evalErr.Error()
	}
	return o
}

// Findings are the drift findings of the latest report.
func (m *Monitor) Findings() []Finding {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.report == nil {
		return nil
	}
	return append([]Finding(nil), m.report.Findings...)
}
