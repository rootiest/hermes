// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package maintenance

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func plan(from, to time.Duration) Plan {
	return Plan{Start: t0.Add(from), End: t0.Add(to), Reason: "x"}
}

func TestPlansAreKeptInOrderAndTakenOnce(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "maintenance")
	if got, err := Plans(p); err != nil || len(got) != 0 {
		t.Fatalf("no file: %v %v", got, err)
	}
	b, err := AddPlan(p, t0, plan(5*time.Hour, 6*time.Hour))
	if err != nil || b.ID != 1 {
		t.Fatalf("%+v %v", b, err)
	}
	a, err := AddPlan(p, t0, plan(time.Hour, 2*time.Hour))
	if err != nil || a.ID != 2 {
		t.Fatalf("%+v %v", a, err)
	}
	if got, _ := Plans(p); len(got) != 2 || got[0].ID != 2 {
		t.Fatalf("the next one first: %+v", got)
	}
	// planning opens nothing: the file the monitors read is not there
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("the window file: %v", err)
	}
	if got, err := DuePlans(p, t0.Add(time.Hour-time.Second)); err != nil || len(got) != 0 {
		t.Errorf("early: %+v %v", got, err)
	}
	if got, err := DuePlans(p, t0.Add(time.Hour)); err != nil || len(got) != 1 || got[0].ID != 2 {
		t.Errorf("due: %+v %v", got, err)
	}
	if got, _ := DuePlans(p, t0.Add(time.Hour)); len(got) != 0 {
		t.Errorf("taken twice: %+v", got)
	}
	if _, ok, err := CancelPlan(p, 2); ok || err != nil {
		t.Errorf("cancelling one that is gone: %v %v", ok, err)
	}
	if c, ok, err := CancelPlan(p, 1); !ok || err != nil || c.ID != 1 {
		t.Errorf("cancel: %+v %v %v", c, ok, err)
	}
	if n, _ := AddPlan(p, t0, plan(time.Hour, 2*time.Hour)); n.ID != 3 {
		t.Errorf("a number was given twice: %+v", n)
	}
}

func TestPlansThatAreRefused(t *testing.T) {
	p := filepath.Join(t.TempDir(), "maintenance")
	if _, err := AddPlan(p, t0, plan(2*time.Hour, 4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]Plan{
		"over its end":   plan(3*time.Hour, 5*time.Hour),
		"over its start": plan(time.Hour, 3*time.Hour),
		"inside it":      plan(150*time.Minute, 3*time.Hour),
		"around it":      plan(time.Hour, 5*time.Hour),
		"too long":       plan(10*time.Hour, 35*time.Hour),
		"too short":      plan(10*time.Hour, 10*time.Hour),
		"too far":        plan(MaxAhead+time.Hour, MaxAhead+2*time.Hour),
	} {
		if _, err := AddPlan(p, t0, bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, ok := range map[string]Plan{"just before": plan(time.Hour, 2*time.Hour), "just after": plan(4*time.Hour, 5*time.Hour)} {
		if _, err := AddPlan(p, t0, ok); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnUnreadablePlanFileIsLeftAlone(t *testing.T) {
	p := filepath.Join(t.TempDir(), "maintenance")
	os.WriteFile(PlansPath(p), []byte("not json"), 0o600)
	if _, err := AddPlan(p, t0, plan(time.Hour, 2*time.Hour)); err == nil {
		t.Error("added to a file that cannot be read")
	}
	if got, err := DuePlans(p, t0.Add(24*time.Hour)); err == nil || len(got) != 0 {
		t.Errorf("%+v %v", got, err)
	}
	if b, _ := os.ReadFile(PlansPath(p)); string(b) != "not json" {
		t.Errorf("overwritten: %q", b)
	}
}

func TestPlansAddedAtTheSameTimeAreAllKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "maintenance")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if _, err := AddPlan(p, t0, plan(time.Duration(i+1)*time.Hour, time.Duration(i+2)*time.Hour)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got, _ := Plans(p); len(got) != 20 {
		t.Errorf("%d of 20 are left", len(got))
	}
}

func TestHistoryIsNewestFirstOnceAndBounded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "maintenance")
	for i := range maxPast + 5 {
		at := t0.Add(time.Duration(i) * time.Hour)
		for range 2 {
			if err := Remember(p, Past{Started: at, Ended: at.Add(time.Minute), How: EndedByHand}); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, err := History(p)
	if err != nil || len(got) != maxPast || !got[0].Started.Equal(t0.Add((maxPast+4)*time.Hour)) {
		t.Fatalf("%d kept, %v, the first %+v", len(got), err, got[0])
	}
	es, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".maintenance-") {
			t.Errorf("a temporary file is left: %s", e.Name())
		}
	}
}
