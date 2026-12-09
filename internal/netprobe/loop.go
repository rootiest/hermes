// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package netprobe

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// Loop measures every Every and runs the speed test every SpeedEvery, one thing at a time: a measurement that falls due during a speed test waits for it,
// so the latency samples never share the line with the test. Each result goes to Publish (when set) and is kept for Latest.
type Loop struct {
	Prober     *Prober
	Every      time.Duration
	Speed      *SpeedTester  // nil: no speed tests
	SpeedEvery time.Duration // default 6h
	First      time.Duration // the wait before the first measurement, default 10s; the first speed test waits one Every more
	Publish    func([]byte)
	Logf       func(format string, a ...any)

	mu     sync.Mutex
	latest *Result
	speed  *Speed
}

// Latest is the last measurement, nil before the first.
func (l *Loop) Latest() *Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.latest
}

// LatestJSON is Latest as served and published, nil before the first.
func (l *Loop) LatestJSON() []byte {
	r := l.Latest()
	if r == nil {
		return nil
	}
	b, _ := json.Marshal(r)
	return b
}

// Run measures until ctx ends.
func (l *Loop) Run(ctx context.Context) {
	first := l.First
	if first <= 0 {
		first = 10 * time.Second
	}
	speedEvery := l.SpeedEvery
	if speedEvery <= 0 {
		speedEvery = 6 * time.Hour
	}
	nextMeasure := time.Now().Add(first)
	nextSpeed := nextMeasure.Add(l.Every)
	for {
		next := nextMeasure
		if l.Speed != nil && nextSpeed.Before(next) {
			next = nextSpeed
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
		now := time.Now()
		if l.Speed != nil && !now.Before(nextSpeed) {
			sp := l.Speed.Run(ctx)
			if sp.Error != "" && l.Logf != nil {
				l.Logf("netprobe: speed test: %s", sp.Error)
			}
			l.mu.Lock()
			l.speed = &sp
			l.mu.Unlock()
			nextSpeed = time.Now().Add(speedEvery)
			// a measurement that fell due meanwhile runs now, after the test, not during it
		}
		if !time.Now().Before(nextMeasure) {
			mctx, cancel := context.WithTimeout(ctx, l.Every)
			r := l.Prober.Measure(mctx)
			cancel()
			if ctx.Err() != nil {
				return
			}
			l.mu.Lock()
			r.Speed = l.speed
			l.latest = &r
			l.mu.Unlock()
			if l.Publish != nil {
				l.Publish(l.LatestJSON())
			}
			// keep to the schedule, but never run two back to back after a long speed test
			for nextMeasure = nextMeasure.Add(l.Every); !nextMeasure.After(time.Now()); {
				nextMeasure = nextMeasure.Add(l.Every)
			}
		}
	}
}
