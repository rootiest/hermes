// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDiff(t *testing.T) {
	same := map[string]string{"/": "ok\n", "/problems": "container a exited (code 1)\n", "/checks": "", "/vitals": "beat 100\nmem_avail_pct 37\nload 0.5 6\ndisk_used_pct 11\n"}
	near := map[string]string{"/": "ok\n", "/problems": "container a exited (code 1)\n", "/checks": "", "/vitals": "beat 160\nmem_avail_pct 39\nload 0.9 6\ndisk_used_pct 11\n"}
	if d := Diff(same, near); len(d) != 0 {
		t.Errorf("clocks and small movements are not differences: %v", d)
	}
	far := map[string]string{"/": "unhealthy\n", "/problems": "container b exited (code 1)\n", "/checks": "x up\n", "/vitals": "beat 160\nmem_avail_pct 80\ntemp 40\ndisk_used_pct 11\n"}
	d := strings.Join(Diff(same, far), "\n")
	for _, want := range []string{"/: old \"ok\", new \"unhealthy\"", "/problems: only in old: container a exited", "/problems: only in new: container b exited", "/checks: only in new: x up", "mem_avail_pct differs", "load only in old", "temp only in new"} {
		if !strings.Contains(d, want) {
			t.Errorf("missing %q in:\n%s", want, d)
		}
	}
}

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, a...))
}

func (l *logSink) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func TestShadowReportsOnlyPersistentDifferences(t *testing.T) {
	var mu sync.Mutex
	round := 0
	same := map[string]string{"/": "ok\n", "/problems": "", "/checks": "", "/vitals": "beat 1\nmem_avail_pct 50\n"}
	other := map[string]string{"/": "ok\n", "/problems": "container x exited (code 1)\n", "/checks": "", "/vitals": "beat 1\nmem_avail_pct 50\n"}
	// Each round fetches old then new. Round 1: a single differing sample (lag). Rounds 3 to 5: three in a row. Then clear.
	fetch := func(addr string) (map[string]string, error) {
		mu.Lock()
		defer mu.Unlock()
		if addr == "old" {
			round++
			if round == 1 || (round >= 3 && round <= 5) {
				return other, nil
			}
		}
		return same, nil
	}
	sink := &logSink{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Shadow(ctx, fetch, "old", "new", 5*time.Millisecond, sink.logf); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := sink.snapshot(); len(got) >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	got := sink.snapshot()
	if len(got) != 2 {
		t.Fatalf("want exactly the persistent difference and the all-clear, got %q", got)
	}
	if !strings.Contains(got[0], "differs from the old heartbeat for 3 samples") || !strings.Contains(got[0], "only in old: container x exited") {
		t.Errorf("first line: %q", got[0])
	}
	if got[1] != "shadow: matches the old heartbeat again" {
		t.Errorf("second line: %q", got[1])
	}
}

func TestShadowReportsAnUnreachableHeartbeat(t *testing.T) {
	fetch := func(addr string) (map[string]string, error) {
		if addr == "old" {
			return nil, errors.New("connection refused")
		}
		return map[string]string{}, nil
	}
	sink := &logSink{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Shadow(ctx, fetch, "old", "new", 5*time.Millisecond, sink.logf); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(sink.snapshot()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := sink.snapshot(); len(got) == 0 || !strings.Contains(got[0], "the old heartbeat is not answering: connection refused") {
		t.Errorf("got %q", got)
	}
}

func TestDiffIgnoresResponseTimesInChecks(t *testing.T) {
	mk := func(checks string) map[string]string {
		return map[string]string{"/": "ok\n", "/problems": "", "/vitals": "", "/checks": checks}
	}
	if d := Diff(mk("ma-zigbee up 1ms 7 devices\nma-thread up 2ms router, 5 routers on x\n"), mk("ma-zigbee up 13ms 7 devices\nma-thread up 1ms router, 5 routers on x\n")); len(d) != 0 {
		t.Errorf("only the timings differ: %v", d)
	}
	if d := Diff(mk("ma-zigbee up 1ms 7 devices\n"), mk("ma-zigbee up 1ms 6 devices\n")); len(d) != 2 {
		t.Errorf("a changed device count is a difference: %v", d)
	}
	if d := Diff(mk("ma-zigbee up 1ms 7 devices\n"), mk("ma-zigbee down frontend not answering\n")); len(d) == 0 {
		t.Error("up versus down is a difference")
	}
}
