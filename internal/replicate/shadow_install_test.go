// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// installRig is the shadow of a service Hermes installs, on a five minute schedule.
func installRig(t *testing.T) *shadowRig {
	r := newShadowRig(t, 5*time.Minute)
	r.sh.Subjects = []ShadowSubject{{Service: "gitea", Subject: "gitea.db", Every: 5 * time.Minute, Install: true, Host: "Heracles"}}
	return r
}

func TestAStandbyKeptCurrentIsNotAFinding(t *testing.T) {
	r := installRig(t)
	r.run("gitea.db", state.VerdictInstalled, "installed generation g1", 4*time.Minute)
	if f := r.check(); len(f) != 0 {
		t.Fatalf("%+v", f)
	}
	if p := r.sh.Problems(); len(p) != 0 {
		t.Errorf("%v", p)
	}
	// logged once, however many checks
	r.check()
	r.check()
	n := 0
	for _, l := range r.logs {
		if strings.Contains(l, "is kept current by Hermes") {
			n++
			if !strings.Contains(l, "on Heracles") {
				t.Errorf("names the host by its nickname: %s", l)
			}
		}
	}
	if n != 1 {
		t.Errorf("logged %d times: %v", n, r.logs)
	}
}

func TestAStandbyNotRefreshedForTwentyMinutesIsAFindingAndAProblem(t *testing.T) {
	r := installRig(t)
	r.run("gitea.db", state.VerdictInstalled, "installed generation g1", 19*time.Minute)
	if f := r.check(); len(f) != 0 {
		t.Fatalf("19 minutes is not stale yet: %+v", f)
	}
	r.run("gitea.db", state.VerdictError, "fetching gitea.db: the owner did not answer", 2*time.Minute)
	r.now = r.now.Add(2 * time.Minute) // 21 minutes since the refresh
	f := r.check()
	if len(f) != 1 || f[0].Code != DriftStandby || f[0].Severity != "warn" || f[0].Service != "gitea" {
		t.Fatalf("%+v", f)
	}
	for _, want := range []string{"gitea.db", "on Heracles", "is out of date: not refreshed for 21 min", "the last refresh was at 2026-10-20 11:41 UTC", "the latest attempt: error: fetching gitea.db: the owner did not answer"} {
		if !strings.Contains(f[0].Message, want) {
			t.Errorf("%q missing from %q", want, f[0].Message)
		}
	}
	p := r.sh.Problems()
	if len(p) != 1 || !strings.HasPrefix(p[0], "standby gitea/gitea.db out of date: not refreshed for 21 min (the last refresh was at 2026-10-20 11:41 UTC); the latest attempt: error: ") {
		t.Errorf("a /problems line, in the status page's kind-name-reason form: %v", p)
	}
	if f := strings.SplitN(p[0], " ", 3); len(f) != 3 || f[0] != "standby" || strings.ContainsAny(f[1], " \t") {
		t.Errorf("the item name is one word: %q", f)
	}
	// refreshed again: gone
	r.run("gitea.db", state.VerdictInstalled, "installed generation g2", time.Minute)
	if f := r.check(); len(f) != 0 || len(r.sh.Problems()) != 0 {
		t.Errorf("cured: %+v %v", f, r.sh.Problems())
	}
}

func TestEvidenceFindingsAreNotProblems(t *testing.T) {
	r := newShadowRig(t, 5*time.Minute) // a subject that is only compared
	r.run("gitea.db", state.VerdictMismatch, "mismatch: users", 3*time.Hour)
	r.run("gitea.db", state.VerdictMismatch, "mismatch: users", 5*time.Minute)
	if f := r.check(); len(f) != 1 || f[0].Code != DriftMismatch {
		t.Fatalf("%+v", f)
	}
	if p := r.sh.Problems(); len(p) != 0 {
		t.Errorf("a mismatch with the old pull is drift, not a standby going out of date: %v", p)
	}
}

func TestNothingInstalledSinceHermesStartedIsAFindingAfterTheLimit(t *testing.T) {
	r := installRig(t)
	r.sh.Started = r.now.Add(-10 * time.Minute)
	if f := r.check(); len(f) != 0 {
		t.Fatalf("not yet: %+v", f)
	}
	r.sh.Started = r.now.Add(-25 * time.Minute)
	f := r.check()
	if len(f) != 1 || !strings.Contains(f[0].Message, "not refreshed since Hermes started 25 min ago") {
		t.Errorf("%+v", f)
	}
	// an old refresh from before the restart counts
	r.run("gitea.db", state.VerdictInstalled, "installed generation g0", 6*time.Minute)
	if f := r.check(); len(f) != 0 {
		t.Errorf("%+v", f)
	}
}

func TestAPromotedOrKilledHostIsLeftAlone(t *testing.T) {
	r := installRig(t)
	quiet := true
	r.sh.Subjects[0].Quiet = func() bool { return quiet }
	r.run("gitea.db", state.VerdictInstalled, "installed generation g1", 3*time.Hour)
	if f := r.check(); len(f) != 0 {
		t.Fatalf("promoted: the standby copies serve and are not refreshed on purpose: %+v", f)
	}
	quiet = false
	if f := r.check(); len(f) != 1 {
		t.Errorf("back at home and three hours old: %+v", f)
	}
}

func TestTheLimitFollowsTheSchedule(t *testing.T) {
	if installStale(5*time.Minute) != 20*time.Minute || installStale(30*time.Minute) != 95*time.Minute || installStale(time.Minute) != 20*time.Minute {
		t.Errorf("%s %s %s", installStale(5*time.Minute), installStale(30*time.Minute), installStale(time.Minute))
	}
}
